package sip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// handlers holds the engine's handlers and optional RFC 4028 session timer
// for requests inside an established dialog. Dialog and OutDialog embed it.
type handlers struct {
	h     atomic.Pointer[port.DialogHandlers]
	timer atomic.Pointer[sessionTimer]
	role  string // "uac" or "uas", set by establish
}

// Handle implements port.Dialog.
func (d *handlers) Handle(h port.DialogHandlers) { d.h.Store(&h) }

// get returns the handlers, zero until Handle is called.
func (d *handlers) get() port.DialogHandlers {
	if h := d.h.Load(); h != nil {
		return *h
	}
	return port.DialogHandlers{}
}

// Dialog roles. sipgo gives both ends of a dialog the same ID, so a call
// the platform places to itself has a UAS and a UAC dialog under one ID;
// the role in the key keeps them apart.
const (
	roleUAS = "uas:"
	roleUAC = "uac:"
)

// establish registers an established dialog under its role and sipgo ID so
// requests inside it reach its call.
func (s *Server) establish(role, id string, d *handlers) (forget func()) {
	d.role = strings.TrimSuffix(role, ":")
	key := role + id
	s.established.Store(key, d)
	return func() { s.established.CompareAndDelete(key, d) }
}

// inDialogEntry finds the established dialog entry of an in-dialog request.
// Requests that match no dialog get 481.
func (s *Server) inDialogEntry(ctx context.Context, req *sip.Request, tx sip.ServerTransaction) (*handlers, bool) {
	for _, key := range dialogKeys(req) {
		if d, ok := s.established.Load(key); ok {
			return d.(*handlers), true
		}
	}
	s.stray.Add(1)
	s.log.InfoContext(ctx, "request matched no dialog")
	s.reply(ctx, req, tx, 481, "Call/Transaction Does Not Exist")
	return nil, false
}

// inDialog finds the dialog of an in-dialog request, received either as
// the callee (UAS) or the caller (UAC) of the dialog. Requests that match
// no dialog get 481.
func (s *Server) inDialog(ctx context.Context, req *sip.Request, tx sip.ServerTransaction) (port.DialogHandlers, bool) {
	d, ok := s.inDialogEntry(ctx, req, tx)
	if !ok {
		return port.DialogHandlers{}, false
	}
	return d.get(), true
}

// dialogKeys returns the keys a request's dialog may be established under:
// as the UAS, the local tag is in To; as the UAC, it is in From.
func dialogKeys(req *sip.Request) []string {
	var keys []string
	if id, err := sip.DialogIDFromRequestUAS(req); err == nil {
		keys = append(keys, roleUAS+id)
	}
	if id, err := sip.DialogIDFromRequestUAC(req); err == nil {
		keys = append(keys, roleUAC+id)
	}
	return keys
}

// isInDialog reports whether a request belongs to an existing dialog.
func isInDialog(req *sip.Request) bool {
	to := req.To()
	return to != nil && to.Params.Has("tag")
}

// requestContext is the logging context of an in-dialog request.
func requestContext(req *sip.Request) context.Context {
	return logging.WithAttrs(context.Background(),
		slog.String("sip_call_id", callID(req)), slog.String("method", req.Method.String()))
}

// onReoffer handles a re-INVITE or an UPDATE. Only offers that keep the
// media are accepted (decided by the engine); others get 488 and the call
// goes on. An UPDATE without SDP only refreshes the session.
func (s *Server) onReoffer(req *sip.Request, tx sip.ServerTransaction) {
	ctx := requestContext(req)
	entry, ok := s.inDialogEntry(ctx, req, tx)
	if !ok {
		return
	}
	h := entry.get()

	var timerSpec sessionTimerSpec
	if req.GetHeader("Session-Expires") != nil {
		var tooSmall time.Duration
		timerSpec, tooSmall = negotiateUAS(req, s.cfg)
		if tooSmall > 0 {
			res := sip.NewResponseFromRequest(req, 422, "Session Interval Too Small", nil)
			res.AppendHeader(sip.NewHeader("Min-SE", strconv.FormatUint(uint64(durationSeconds(tooSmall)), 10)))
			if err := tx.Respond(res); err != nil {
				s.log.WarnContext(ctx, "send response failed", "code", 422, "err", err)
			}
			return
		}
	}

	if req.Method == sip.UPDATE && len(req.Body()) == 0 {
		s.log.DebugContext(ctx, "session refreshed")
		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		appendTimerResponseHeaders(res, timerSpec)
		if err := tx.Respond(res); err != nil {
			s.log.WarnContext(ctx, "send response failed", "code", 200, "err", err)
		}
		if timerSpec.active() {
			entry.timer.Load().reset(timerSpec.interval, timerSpec.refresher == entry.role)
		}
		return
	}
	answer, err := reoffer(h, req.Method.String(), req.Body())
	if err != nil {
		s.reply(ctx, req, tx, 488, "Not Acceptable Here")
		return
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", answer)
	if t := s.transport(req.Transport()); t != nil {
		res.AppendHeader(sip.HeaderClone(&t.contact))
	}
	res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	appendTimerResponseHeaders(res, timerSpec)
	if err := tx.Respond(res); err != nil {
		s.log.WarnContext(ctx, "send response failed", "code", 200, "err", err)
	}
	if timerSpec.active() {
		entry.timer.Load().reset(timerSpec.interval, timerSpec.refresher == entry.role)
	}
}

func reoffer(h port.DialogHandlers, method string, offer []byte) ([]byte, error) {
	if h.Reoffer == nil {
		return nil, errors.New("sip: the call takes no offers")
	}
	return h.Reoffer(method, offer)
}

// DTMF content types of SIP INFO. dtmf-relay is the common one (Cisco,
// FreeSWITCH, Asterisk); application/dtmf carries the digit alone.
const (
	contentDTMFRelay = "application/dtmf-relay"
	contentDTMF      = "application/dtmf"
)

// onInfo handles a SIP INFO carrying a DTMF digit.
func (s *Server) onInfo(req *sip.Request, tx sip.ServerTransaction) {
	ctx := requestContext(req)
	h, ok := s.inDialog(ctx, req, tx)
	if !ok {
		return
	}
	contentType := ""
	if ct := req.ContentType(); ct != nil {
		contentType, _, _ = strings.Cut(strings.ToLower(ct.Value()), ";")
		contentType = strings.TrimSpace(contentType)
	}
	digit, duration, err := parseDTMF(contentType, req.Body())
	switch {
	case errors.Is(err, errNotDTMF):
		if h.Request != nil {
			s.handleInDialogRequest(ctx, req, tx, h)
			return
		}
		s.log.InfoContext(ctx, "INFO without DTMF refused", "content_type", contentType)
		s.reply(ctx, req, tx, 415, "Unsupported Media Type")
		return
	case err != nil:
		s.log.InfoContext(ctx, "INFO with bad DTMF refused", "err", err)
		s.reply(ctx, req, tx, 400, "Bad Request")
		return
	}
	s.reply(ctx, req, tx, 200, "OK")
	if h.DTMF != nil {
		h.DTMF(digit, duration)
	}
}

func (s *Server) onRefer(ctx context.Context, req *sip.Request, tx sip.ServerTransaction, h port.DialogHandlers) {
	ref := req.GetHeader("Refer-To")
	if ref == nil || strings.TrimSpace(ref.Value()) == "" {
		s.reply(ctx, req, tx, 400, "Bad Request")
		return
	}
	target := strings.TrimSpace(ref.Value())
	if r, ok := ref.(*sip.ReferToHeader); ok {
		target = r.Address.String()
	} else if s, ok := strings.CutPrefix(target, "<"); ok {
		if u, _, ok := strings.Cut(s, ">"); ok {
			target = u
		}
	}
	s.reply(ctx, req, tx, 202, "Accepted")
	if h.Refer != nil {
		h.Refer(target, headerMap(req))
	}
}

func (s *Server) handleInDialogRequest(ctx context.Context, req *sip.Request, tx sip.ServerTransaction, h port.DialogHandlers) {
	if h.Request == nil {
		s.reply(ctx, req, tx, 405, "Method Not Allowed")
		return
	}
	ct := ""
	if hdr := req.ContentType(); hdr != nil {
		ct = hdr.Value()
	}
	resp := h.Request(ctx, port.InboundRequest{
		Method:      req.Method.String(),
		Headers:     headerMap(req),
		ContentType: ct,
		Body:        string(req.Body()),
	})
	code := resp.Code
	if code < 100 || code > 699 {
		code = 501
	}
	reason := resp.Reason
	if reason == "" {
		reason = http.StatusText(code)
	}
	res := sip.NewResponseFromRequest(req, code, reason, []byte(resp.Body))
	if resp.ContentType != "" {
		res.AppendHeader(sip.NewHeader("Content-Type", resp.ContentType))
	}
	for _, hdr := range toHeaders(resp.Headers) {
		res.AppendHeader(hdr)
	}
	if err := tx.Respond(res); err != nil {
		s.log.WarnContext(ctx, "send response failed", "code", code, "err", err)
	}
}

func headerMap(msg interface{ Headers() []sip.Header }) map[string][]string {
	out := make(map[string][]string)
	for _, h := range msg.Headers() {
		out[h.Name()] = append(out[h.Name()], h.Value())
	}
	return out
}

var errNotDTMF = errors.New("sip: not a DTMF content type")

// parseDTMF reads the digit of an INFO body. A missing duration is 0.
func parseDTMF(contentType string, body []byte) (rune, time.Duration, error) {
	var signal, duration string
	switch contentType {
	case contentDTMF:
		signal = strings.TrimSpace(string(body))
	case contentDTMFRelay:
		for line := range strings.Lines(string(body)) {
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "signal":
				signal = strings.TrimSpace(value)
			case "duration":
				duration = strings.TrimSpace(value)
			}
		}
	default:
		return 0, 0, errNotDTMF
	}
	digit, ok := dtmfDigit(signal)
	if !ok {
		return 0, 0, fmt.Errorf("sip: DTMF signal %q", signal)
	}
	var d time.Duration
	if duration != "" {
		ms, err := strconv.Atoi(duration)
		if err != nil || ms < 0 {
			return 0, 0, fmt.Errorf("sip: DTMF duration %q", duration)
		}
		d = time.Duration(ms) * time.Millisecond
	}
	return digit, d, nil
}

// dtmfDigit reads a signal: a digit character, or its RFC 4733 event
// number (some gateways send 10 for * and 11 for #).
func dtmfDigit(signal string) (rune, bool) {
	if n, err := strconv.Atoi(signal); err == nil && n >= 10 && n < len(sipstage.DTMFDigits) {
		return rune(sipstage.DTMFDigits[n]), true
	}
	if len(signal) == 1 {
		if i := strings.IndexByte(sipstage.DTMFDigits, strings.ToUpper(signal)[0]); i >= 0 {
			return rune(sipstage.DTMFDigits[i]), true
		}
	}
	return 0, false
}

// dialogSender is the subset of sipgo dialog sessions used to send in-dialog
// requests and re-INVITE ACKs.
type dialogSender interface {
	Do(context.Context, *sip.Request) (*sip.Response, error)
	WriteRequest(*sip.Request) error
}

// sendDTMF sends a digit in an INFO inside dlg, to target.
func sendDTMF(ctx context.Context, dlg dialogSender, target sip.Uri, digit rune, duration time.Duration) error {
	req := sip.NewRequest(sip.INFO, *target.Clone())
	req.AppendHeader(sip.NewHeader("Content-Type", contentDTMFRelay))
	req.SetBody(fmt.Appendf(nil, "Signal=%c\r\nDuration=%d\r\n", digit, duration.Milliseconds()))
	res, err := dlg.Do(ctx, req)
	if err != nil {
		return fmt.Errorf("sip: info: %w", err)
	}
	if !res.IsSuccess() {
		return fmt.Errorf("sip: info rejected with %d %s", res.StatusCode, res.Reason)
	}
	return nil
}

// sendReinvite sends an in-dialog INVITE with sdp, acknowledges a 2xx with
// ACK, and returns the remote SDP answer.
func sendReinvite(ctx context.Context, dlg dialogSender, target sip.Uri, sdp []byte, headers []sipstage.Header) ([]byte, error) {
	req := sip.NewRequest(sip.INVITE, *target.Clone())
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	for _, h := range toHeaders(headers) {
		req.AppendHeader(h)
	}
	req.SetBody(sdp)
	res, err := dlg.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("sip: reinvite: %w", err)
	}
	if !res.IsSuccess() {
		return nil, &port.RejectedError{Code: res.StatusCode, Reason: res.Reason}
	}
	ack := sip.NewRequest(sip.ACK, *target.Clone())
	if cseq := req.CSeq(); cseq != nil {
		ack.AppendHeader(&sip.CSeqHeader{SeqNo: cseq.SeqNo, MethodName: sip.ACK})
	}
	if err := dlg.WriteRequest(ack); err != nil {
		return nil, fmt.Errorf("sip: reinvite ack: %w", err)
	}
	return res.Body(), nil
}

// sendRefer sends an in-dialog RFC 3515 REFER request.
func sendRefer(ctx context.Context, dlg dialogSender, target sip.Uri, referTo string, headers []sipstage.Header) error {
	req := sip.NewRequest(sip.REFER, *target.Clone())
	req.AppendHeader(sip.NewHeader("Refer-To", referTo))
	for _, h := range toHeaders(headers) {
		req.AppendHeader(h)
	}
	res, err := dlg.Do(ctx, req)
	if err != nil {
		return fmt.Errorf("sip: refer: %w", err)
	}
	if !res.IsSuccess() {
		return &port.RejectedError{Code: res.StatusCode, Reason: res.Reason}
	}
	return nil
}

// sendRequest sends an arbitrary in-dialog SIP request and returns the response.
func sendRequest(ctx context.Context, dlg dialogSender, target sip.Uri, in sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	method := sip.RequestMethod(strings.ToUpper(strings.TrimSpace(in.Method)))
	if method == "" {
		return sipstage.SIPResponse{}, fmt.Errorf("sip: method is required: %w", sipstage.ErrInvalidArgument)
	}
	req := sip.NewRequest(method, *target.Clone())
	if in.ContentType != "" {
		req.AppendHeader(sip.NewHeader("Content-Type", in.ContentType))
	}
	for _, h := range toHeaders(in.Headers) {
		req.AppendHeader(h)
	}
	if in.Body != "" {
		req.SetBody([]byte(in.Body))
	}
	res, err := dlg.Do(ctx, req)
	if err != nil {
		return sipstage.SIPResponse{}, fmt.Errorf("sip: %s: %w", method, err)
	}
	return sipstage.SIPResponse{
		Code:    res.StatusCode,
		Reason:  res.Reason,
		Headers: headerMap(res),
		Body:    string(res.Body()),
	}, nil
}
