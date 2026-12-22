package sip

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const defaultFromUser = "sipstage"

// dialTransports are the transports a target may name.
var dialTransports = []string{sipstage.TransportUDP, sipstage.TransportTCP, sipstage.TransportTLS}

// Target implements port.Dialer. When proxy is set, the proxy determines the
// next-hop host and transport; otherwise the target URI does.
func (s *Server) Target(uri, proxy string) (port.DialTarget, error) {
	_, _, transport, host, err := resolveRoute(uri, proxy)
	if err != nil {
		return port.DialTarget{}, err
	}
	return port.DialTarget{Host: host, Transport: transport}, nil
}

// resolveRoute parses targetURI and optional proxyURI. When proxyURI is set,
// route carries the loose-routing proxy URI (with ";lr"), and transport and
// nextHost come from the proxy; otherwise route is nil and they come from
// targetURI.
func resolveRoute(targetURI, proxyURI string) (target sip.Uri, route *sip.Uri, transport, nextHost string, err error) {
	target, transport, err = parseTarget(targetURI)
	if err != nil {
		return target, nil, "", "", err
	}
	nextHost = target.Host
	if proxyURI == "" {
		return target, nil, transport, nextHost, nil
	}
	proxy, proxyTransport, err := parseProxy(proxyURI)
	if err != nil {
		return target, nil, "", "", err
	}
	return target, &proxy, proxyTransport, proxy.Host, nil
}

// parseTarget parses a dialable sip or sips URI with a user part and
// returns the transport to place the call over. sipgo would send a sips URI
// without a transport parameter over UDP; RFC 3261 wants TLS.
func parseTarget(uri string) (sip.Uri, string, error) {
	u, transport, err := parseSIPURI("target", uri)
	if err != nil {
		return u, "", err
	}
	if u.User == "" {
		return u, "", fmt.Errorf("sip: target %q must be sip:user@host[:port]: %w", uri, sipstage.ErrInvalidArgument)
	}
	return u, transport, nil
}

// parseProxy parses an outbound proxy SIP URI (user part optional) and
// ensures the RFC 3261 loose-routing ";lr" parameter is set.
func parseProxy(uri string) (sip.Uri, string, error) {
	u, transport, err := parseSIPURI("proxy", uri)
	if err != nil {
		return u, "", err
	}
	if u.UriParams == nil {
		u.UriParams = sip.NewParams()
	}
	if !u.UriParams.Has("lr") {
		u.UriParams.Add("lr", "")
	}
	return u, transport, nil
}

// parseSIPURI parses a sip/sips URI with a host and extracts its transport.
func parseSIPURI(label, raw string) (sip.Uri, string, error) {
	var u sip.Uri
	if err := sip.ParseUri(raw, &u); err != nil {
		return u, "", fmt.Errorf("sip: %s %q: %w: %w", label, raw, sipstage.ErrInvalidArgument, err)
	}
	transport := sipstage.TransportUDP
	if u.Scheme == "sips" {
		transport = sipstage.TransportTLS
	}
	if u.UriParams != nil {
		if v, ok := u.UriParams.Get("transport"); ok && v != "" {
			transport = strings.ToLower(v)
		}
	}
	switch {
	case u.Scheme != "sip" && u.Scheme != "sips":
		return u, "", fmt.Errorf("sip: %s %q must use the sip or sips scheme: %w", label, raw, sipstage.ErrInvalidArgument)
	case u.Host == "":
		return u, "", fmt.Errorf("sip: %s %q must include a host: %w", label, raw, sipstage.ErrInvalidArgument)
	case !slices.Contains(dialTransports, transport):
		return u, "", fmt.Errorf("sip: %s %q: transport must be udp, tcp or tls: %w", label, raw, sipstage.ErrInvalidArgument)
	case u.Scheme == "sips" && transport == sipstage.TransportUDP:
		return u, "", fmt.Errorf("sip: %s %q: sips needs tls: %w", label, raw, sipstage.ErrInvalidArgument)
	}
	return u, transport, nil
}

// parseFrom builds the From URI from a user part, "user@domain", or full SIP URI.
func parseFrom(raw, defaultHost string) (sip.Uri, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return sip.Uri{Scheme: "sip", User: defaultFromUser, Host: defaultHost}, nil
	}
	if strings.HasPrefix(raw, "sip:") || strings.HasPrefix(raw, "sips:") {
		var u sip.Uri
		if err := sip.ParseUri(raw, &u); err != nil {
			return sip.Uri{}, fmt.Errorf("sip: from %q: %w: %w", raw, sipstage.ErrInvalidArgument, err)
		}
		if (u.Scheme != "sip" && u.Scheme != "sips") || u.User == "" || u.Host == "" {
			return sip.Uri{}, fmt.Errorf("sip: from %q must be sip:user@host: %w", raw, sipstage.ErrInvalidArgument)
		}
		return u, nil
	}
	if strings.Contains(raw, "@") {
		var u sip.Uri
		if err := sip.ParseUri("sip:"+raw, &u); err != nil {
			return sip.Uri{}, fmt.Errorf("sip: from %q: %w: %w", raw, sipstage.ErrInvalidArgument, err)
		}
		if u.User == "" || u.Host == "" {
			return sip.Uri{}, fmt.Errorf("sip: from %q must be user@host: %w", raw, sipstage.ErrInvalidArgument)
		}
		return u, nil
	}
	return sip.Uri{Scheme: "sip", User: raw, Host: defaultHost}, nil
}

// Dial implements port.Dialer: it sends an INVITE over the transport the
// target (or outbound proxy) names and returns the early dialog.
func (s *Server) Dial(ctx context.Context, req sipstage.DialRequest, offer []byte) (port.OutboundDialog, error) {
	target, route, transport, _, err := resolveRoute(req.Target, req.Proxy)
	if err != nil {
		return nil, err
	}
	t := s.transport(transport)
	if t == nil {
		return nil, fmt.Errorf("sip: %s is not enabled: %w", transport, sipstage.ErrInvalidArgument)
	}
	fromAddr, err := parseFrom(req.From, t.public.Addr().String())
	if err != nil {
		return nil, err
	}

	// The Call-ID is chosen here so the dialog can be traced from the INVITE on.
	callID := rand.Text()
	fromTag := sip.GenerateTagN(16)
	buildInvite := func(se, minSE time.Duration, cseq uint32) *sip.Request {
		inv := sip.NewRequest(sip.INVITE, *target.Clone())
		inv.SetTransport(strings.ToUpper(transport))
		if route != nil {
			inv.AppendHeader(&sip.RouteHeader{Address: *route.Clone()})
		}
		cid := sip.CallIDHeader(callID)
		inv.AppendHeader(&cid)
		if cseq > 0 {
			inv.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.INVITE})
		}
		from := &sip.FromHeader{
			DisplayName: req.DisplayName,
			Address:     *fromAddr.Clone(),
			Params:      sip.NewParams(),
		}
		from.Params.Add("tag", fromTag)
		to := &sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: target.User, Host: target.Host, Port: target.Port}}
		inv.AppendHeader(from)
		inv.AppendHeader(to)
		inv.AppendHeader(sip.NewHeader("Allow", supportedAllow))
		inv.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		if se > 0 {
			inv.AppendHeader(sip.NewHeader("Supported", "timer"))
			inv.AppendHeader(sip.NewHeader("Session-Expires", strconv.FormatUint(uint64(durationSeconds(se)), 10)))
			inv.AppendHeader(sip.NewHeader("Min-SE", strconv.FormatUint(uint64(durationSeconds(minSE)), 10)))
		}
		for _, h := range toHeaders(req.Headers) {
			inv.AppendHeader(h)
		}
		inv.SetBody(offer)
		return inv
	}

	initSE := s.cfg.SessionExpires
	initMinSE := effectiveMinSE(s.cfg)
	invite := buildInvite(initSE, initMinSE, 0)

	d := &OutDialog{
		invite:         invite,
		buildInvite:    buildInvite,
		t:              t,
		username:       req.Username,
		password:       req.Password,
		sessionExpires: initSE,
		minSE:          initMinSE,
		srv:            s,
		forget:         func() {},
	}
	toAddr := sip.Uri{Scheme: "sip", User: target.User, Host: target.Host, Port: target.Port}
	d.info = sipstage.CallInfo{
		Number:     target.User,
		From:       fromAddr.String(),
		To:         toAddr.String(),
		RequestURI: target.String(),
		SIPCallID:  callID,
		Transport:  t.name,
		Codecs:     sdpCodecs(offer),
	}
	d.transport = d.info.Transport
	d.unregister = traces.register(d.info.SIPCallID, s, &d.traceBuffer)

	dlg, err := t.clientDialogs.WriteInvite(ctx, invite)
	if err != nil {
		d.unregister()
		return nil, fmt.Errorf("sip: send INVITE: %w", err)
	}
	d.dlg = dlg
	s.log.DebugContext(ctx, "INVITE sent", "target", req.Target, "sip_call_id", d.info.SIPCallID)
	return d, nil
}

// OutDialog is an outbound INVITE dialog. It implements port.OutboundDialog.
type OutDialog struct {
	traceBuffer
	handlers

	dlg            *sipgo.DialogClientSession
	invite         *sip.Request
	buildInvite    func(se, minSE time.Duration, cseq uint32) *sip.Request
	t              *transport
	info           sipstage.CallInfo
	username       string
	password       string
	sessionExpires time.Duration
	minSE          time.Duration
	timerSpec      sessionTimerSpec
	remoteAllowUpd bool
	unregister     func()
	forget         func() // set once answered; see Server.establish
	srv            *Server
	closeOnce      sync.Once
}

// Info implements port.OutboundDialog.
func (d *OutDialog) Info() sipstage.CallInfo { return d.info }

// WaitAnswer implements port.OutboundDialog.
func (d *OutDialog) WaitAnswer(ctx context.Context, onProgress func(code int, reason string, sdp []byte)) ([]byte, error) {
	opts := sipgo.AnswerOptions{
		Username: d.username,
		Password: d.password,
		OnResponse: func(res *sip.Response) error {
			if res.IsProvisional() {
				onProgress(res.StatusCode, res.Reason, sdpBody(res))
			}
			return nil
		},
	}
	for attempt := range 2 {
		err := d.dlg.WaitAnswer(ctx, opts)
		var rejected *sipgo.ErrDialogResponse
		if errors.As(err, &rejected) {
			// RFC 4028 §7.3: on 422 Session Interval Too Small, retry once using Min-SE.
			if attempt == 0 && rejected.Res.StatusCode == 422 && d.buildInvite != nil {
				if minSec := parseHeaderSeconds(rejected.Res.GetHeader("Min-SE")); minSec > 0 {
					bumped := time.Duration(minSec) * time.Second
					if bumped > d.sessionExpires {
						d.sessionExpires = bumped
						if bumped > d.minSE {
							d.minSE = bumped
						}
						_ = d.dlg.Close()
						retryInv := d.buildInvite(d.sessionExpires, d.minSE, 2)
						d.invite = retryInv
						dlg, werr := d.t.clientDialogs.WriteInvite(ctx, retryInv)
						if werr != nil {
							return nil, fmt.Errorf("sip: retry INVITE after 422: %w", werr)
						}
						d.dlg = dlg
						continue
					}
				}
			}
			return nil, &port.RejectedError{Code: rejected.Res.StatusCode, Reason: rejected.Res.Reason}
		}
		if err != nil {
			return nil, fmt.Errorf("sip: wait answer: %w", err)
		}
		break
	}
	d.forget = d.srv.establish(roleUAC, d.dlg.ID, &d.handlers)
	d.timerSpec = negotiateUAC(d.dlg.InviteResponse)
	d.remoteAllowUpd = allowUpdate(d.dlg.InviteResponse)
	return d.dlg.InviteResponse.Body(), nil
}

// Ack implements port.OutboundDialog.
func (d *OutDialog) Ack(ctx context.Context) error {
	if err := d.dlg.Ack(ctx); err != nil {
		return fmt.Errorf("sip: ack: %w", err)
	}
	if d.timerSpec.active() {
		d.startTimer(d.timerSpec)
	}
	return nil
}

func (d *OutDialog) startTimer(spec sessionTimerSpec) {
	st := startSessionTimer(
		d.dlg.Context(),
		spec.interval,
		spec.refresher == "uac",
		d.srv.log,
		func(ctx context.Context, interval time.Duration) (time.Duration, bool, error) {
			target, err := d.remoteTarget()
			if err != nil {
				return 0, false, err
			}
			return sendSessionRefresh(
				ctx, d.dlg, target, "uac",
				interval, effectiveMinSE(d.srv.cfg), d.remoteAllowUpd, d.get().LocalSDP,
			)
		},
		func(ctx context.Context) {
			_ = d.Bye(ctx, nil)
		},
	)
	d.timer.Store(st)
}

// remoteTarget is where requests inside the dialog go: the callee's
// Contact; sipgo adds the dialog headers and the route set.
func (d *OutDialog) remoteTarget() (sip.Uri, error) {
	if d.dlg.InviteResponse == nil {
		return sip.Uri{}, errors.New("sip: no response to the INVITE yet")
	}
	target := d.invite.Recipient
	if c := d.dlg.InviteResponse.Contact(); c != nil {
		target = c.Address
	}
	return target, nil
}

// SendDTMF implements port.OutboundDialog.
func (d *OutDialog) SendDTMF(ctx context.Context, digit rune, duration time.Duration) error {
	target, err := d.remoteTarget()
	if err != nil {
		return err
	}
	return sendDTMF(ctx, d.dlg, target, digit, duration)
}

// Reinvite implements port.OutboundDialog.
func (d *OutDialog) Reinvite(ctx context.Context, sdp []byte, headers []sipstage.Header) ([]byte, error) {
	target, err := d.remoteTarget()
	if err != nil {
		return nil, err
	}
	return sendReinvite(ctx, d.dlg, target, sdp, headers)
}

// Refer implements port.OutboundDialog.
func (d *OutDialog) Refer(ctx context.Context, referTo string, headers []sipstage.Header) error {
	target, err := d.remoteTarget()
	if err != nil {
		return err
	}
	return sendRefer(ctx, d.dlg, target, referTo, headers)
}

// Request implements port.OutboundDialog.
func (d *OutDialog) Request(ctx context.Context, req sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	target, err := d.remoteTarget()
	if err != nil {
		return sipstage.SIPResponse{}, err
	}
	return sendRequest(ctx, d.dlg, target, req)
}

// Bye implements port.OutboundDialog.
func (d *OutDialog) Bye(ctx context.Context, headers []sipstage.Header) error {
	target, err := d.remoteTarget()
	if err != nil {
		return fmt.Errorf("sip: bye: %w", err)
	}
	bye := sip.NewRequest(sip.BYE, *target.Clone())
	for _, h := range toHeaders(headers) {
		bye.AppendHeader(h)
	}
	if err := d.dlg.WriteBye(ctx, bye); err != nil {
		return fmt.Errorf("sip: bye: %w", err)
	}
	return nil
}

// Done implements port.OutboundDialog.
func (d *OutDialog) Done() <-chan struct{} { return d.dlg.Context().Done() }

// Close implements port.OutboundDialog.
func (d *OutDialog) Close() {
	d.closeOnce.Do(func() {
		d.forget()
		d.unregister()
		_ = d.dlg.Close()
	})
}

// sdpBody returns the SDP of a message, nil if it carries none.
func sdpBody(m interface {
	ContentType() *sip.ContentTypeHeader
	Body() []byte
}) []byte {
	ct := m.ContentType()
	if ct == nil || !strings.EqualFold(strings.TrimSpace(strings.Split(ct.Value(), ";")[0]), "application/sdp") {
		return nil
	}
	return m.Body()
}
