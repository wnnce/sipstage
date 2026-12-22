package sip

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

const supportedAllow = "INVITE, ACK, BYE, CANCEL, OPTIONS, UPDATE, INFO, REFER, MESSAGE"

// Dialog is one inbound INVITE dialog. It implements port.InboundDialog.
type Dialog struct {
	traceBuffer
	handlers

	req               *sip.Request
	dlg               *sipgo.DialogServerSession
	info              sipstage.CallInfo
	cfg               Config
	timerSpec         sessionTimerSpec
	remoteAllowUpdate bool
	log               *slog.Logger
}

func newDialog(req *sip.Request, dlg *sipgo.DialogServerSession, cfg Config, timerSpec sessionTimerSpec, log *slog.Logger) *Dialog {
	d := &Dialog{
		req:               req,
		dlg:               dlg,
		info:              describe(req),
		cfg:               cfg,
		timerSpec:         timerSpec,
		remoteAllowUpdate: allowUpdate(req),
		log:               log,
	}
	d.transport = d.info.Transport
	// The INVITE was read before the dialog existed, so it is added here.
	d.record("rx", req.Source(), req.String())
	return d
}

// Info implements port.InboundDialog.
func (d *Dialog) Info() sipstage.CallInfo { return d.info }

// Offer implements port.InboundDialog.
func (d *Dialog) Offer() []byte { return d.req.Body() }

// Respond implements port.InboundDialog.
func (d *Dialog) Respond(code int, reason string, headers []sipstage.Header) error {
	if err := d.dlg.Respond(code, reason, nil, toHeaders(headers)...); err != nil {
		return fmt.Errorf("sip: respond %d: %w", code, err)
	}
	return nil
}

// EarlyMedia implements port.InboundDialog. The 183 is sent once: without
// 100rel (unsupported) provisional responses are not retransmitted.
func (d *Dialog) EarlyMedia(sdp []byte, headers []sipstage.Header) error {
	hdrs := append(toHeaders(headers), sip.NewHeader("Content-Type", "application/sdp"))
	if err := d.dlg.Respond(183, "Session Progress", sdp, hdrs...); err != nil {
		return fmt.Errorf("sip: early media: %w", err)
	}
	return nil
}

// Answer implements port.InboundDialog. It returns once the ACK arrives.
func (d *Dialog) Answer(sdp []byte, headers []sipstage.Header) error {
	hdrs := append(toHeaders(headers),
		sip.NewHeader("Content-Type", "application/sdp"),
		sip.NewHeader("Allow", supportedAllow),
	)
	hdrs = appendTimerHeaders(hdrs, d.timerSpec)
	if err := d.dlg.Respond(200, "OK", sdp, hdrs...); err != nil {
		return fmt.Errorf("sip: answer: %w", err)
	}
	if d.timerSpec.active() {
		d.startTimer(d.timerSpec)
	}
	return nil
}

func (d *Dialog) startTimer(spec sessionTimerSpec) {
	st := startSessionTimer(
		d.dlg.Context(),
		spec.interval,
		spec.refresher == "uas",
		d.log,
		func(ctx context.Context, interval time.Duration) (time.Duration, bool, error) {
			return sendSessionRefresh(
				ctx, d.dlg, d.req.Contact().Address, "uas",
				interval, effectiveMinSE(d.cfg), d.remoteAllowUpdate, d.get().LocalSDP,
			)
		},
		func(ctx context.Context) {
			_ = d.Bye(ctx, nil)
		},
	)
	d.timer.Store(st)
}

// Bye implements port.InboundDialog.
func (d *Dialog) Bye(ctx context.Context, headers []sipstage.Header) error {
	bye := sip.NewRequest(sip.BYE, d.req.Contact().Address)
	for _, h := range toHeaders(headers) {
		bye.AppendHeader(h)
	}
	if err := d.dlg.WriteBye(ctx, bye); err != nil {
		return fmt.Errorf("sip: bye: %w", err)
	}
	return nil
}

// SendDTMF implements port.InboundDialog.
func (d *Dialog) SendDTMF(ctx context.Context, digit rune, duration time.Duration) error {
	return sendDTMF(ctx, d.dlg, d.req.Contact().Address, digit, duration)
}

// Reinvite implements port.InboundDialog.
func (d *Dialog) Reinvite(ctx context.Context, sdp []byte, headers []sipstage.Header) ([]byte, error) {
	return sendReinvite(ctx, d.dlg, d.req.Contact().Address, sdp, headers)
}

// Refer implements port.InboundDialog.
func (d *Dialog) Refer(ctx context.Context, referTo string, headers []sipstage.Header) error {
	return sendRefer(ctx, d.dlg, d.req.Contact().Address, referTo, headers)
}

// Request implements port.InboundDialog.
func (d *Dialog) Request(ctx context.Context, req sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	return sendRequest(ctx, d.dlg, d.req.Contact().Address, req)
}

// Done implements port.InboundDialog.
func (d *Dialog) Done() <-chan struct{} { return d.dlg.Context().Done() }

// describe extracts the facts of an INVITE.
func describe(req *sip.Request) sipstage.CallInfo {
	info := sipstage.CallInfo{
		Number:     req.Recipient.User,
		RequestURI: req.Recipient.String(),
		SIPCallID:  callID(req),
		Transport:  strings.ToLower(req.Transport()),
		Headers:    make(map[string][]string),
		Codecs:     sdpCodecs(req.Body()),
	}
	if ap, err := netip.ParseAddrPort(req.Source()); err == nil {
		info.Source = ap
	}
	if h := req.From(); h != nil {
		info.From = h.Address.String()
	}
	if h := req.To(); h != nil {
		info.To = h.Address.String()
	}
	for _, h := range req.Headers() {
		info.Headers[h.Name()] = append(info.Headers[h.Name()], h.Value())
	}
	return info
}

// sdpCodecs lists the encoding names in the SDP's rtpmap lines, in order.
func sdpCodecs(body []byte) []string {
	var codecs []string
	for line := range strings.Lines(string(body)) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "a=rtpmap:")
		if !ok {
			continue
		}
		if _, enc, ok := strings.Cut(rest, " "); ok {
			name, _, _ := strings.Cut(enc, "/")
			codecs = append(codecs, strings.ToUpper(name))
		}
	}
	return codecs
}

func toHeaders(hs []sipstage.Header) []sip.Header {
	out := make([]sip.Header, 0, len(hs))
	for _, h := range hs {
		out = append(out, sip.NewHeader(h.Name, h.Value))
	}
	return out
}
