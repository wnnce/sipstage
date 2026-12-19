package sip

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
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

// Target implements port.Dialer. The transport is the URI's transport
// parameter, else tls for sips and udp otherwise.
func (s *Server) Target(uri string) (port.DialTarget, error) {
	target, transport, err := parseTarget(uri)
	if err != nil {
		return port.DialTarget{}, err
	}
	return port.DialTarget{Host: target.Host, Transport: transport}, nil
}

// parseTarget parses a dialable sip or sips URI with a user part and
// returns the transport to place the call over. sipgo would send a sips URI
// without a transport parameter over UDP; RFC 3261 wants TLS.
func parseTarget(uri string) (sip.Uri, string, error) {
	var target sip.Uri
	if err := sip.ParseUri(uri, &target); err != nil {
		return target, "", fmt.Errorf("sip: target %q: %w: %w", uri, sipstage.ErrInvalidArgument, err)
	}
	transport := sipstage.TransportUDP
	if target.Scheme == "sips" {
		transport = sipstage.TransportTLS
	}
	if target.UriParams != nil {
		if v, ok := target.UriParams.Get("transport"); ok && v != "" {
			transport = strings.ToLower(v)
		}
	}
	switch {
	case target.Scheme != "sip" && target.Scheme != "sips":
		return target, "", fmt.Errorf("sip: target %q must use the sip or sips scheme: %w", uri, sipstage.ErrInvalidArgument)
	case target.User == "" || target.Host == "":
		return target, "", fmt.Errorf("sip: target %q must be sip:user@host[:port]: %w", uri, sipstage.ErrInvalidArgument)
	case !slices.Contains(dialTransports, transport):
		return target, "", fmt.Errorf("sip: target %q: transport must be udp, tcp or tls: %w", uri, sipstage.ErrInvalidArgument)
	case target.Scheme == "sips" && transport == sipstage.TransportUDP:
		return target, "", fmt.Errorf("sip: target %q: sips needs tls: %w", uri, sipstage.ErrInvalidArgument)
	}
	return target, transport, nil
}

// Dial implements port.Dialer: it sends an INVITE over the transport the
// target names and returns the early dialog.
func (s *Server) Dial(ctx context.Context, req sipstage.DialRequest, offer []byte) (port.OutboundDialog, error) {
	target, transport, err := parseTarget(req.Target)
	if err != nil {
		return nil, err
	}
	t := s.transport(transport)
	if t == nil {
		return nil, fmt.Errorf("sip: %s is not enabled: %w", transport, sipstage.ErrInvalidArgument)
	}
	invite := sip.NewRequest(sip.INVITE, target)
	invite.SetTransport(strings.ToUpper(transport))

	fromUser := req.From
	if fromUser == "" {
		fromUser = defaultFromUser
	}
	from := &sip.FromHeader{
		DisplayName: req.DisplayName,
		Address:     sip.Uri{Scheme: "sip", User: fromUser, Host: t.public.Addr().String()},
		Params:      sip.NewParams(),
	}
	from.Params.Add("tag", sip.GenerateTagN(16))
	to := &sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: target.User, Host: target.Host, Port: target.Port}}

	// The Call-ID is chosen here so the dialog can be traced from the INVITE on.
	callID := sip.CallIDHeader(rand.Text())
	invite.AppendHeader(&callID)
	invite.AppendHeader(from)
	invite.AppendHeader(to)
	invite.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	for _, h := range toHeaders(req.Headers) {
		invite.AppendHeader(h)
	}
	invite.SetBody(offer)

	d := &OutDialog{invite: invite, username: req.Username, password: req.Password, srv: s, forget: func() {}}
	d.info = sipstage.CallInfo{
		Number:     target.User,
		From:       from.Address.String(),
		To:         to.Address.String(),
		RequestURI: target.String(),
		SIPCallID:  callID.Value(),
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

	dlg        *sipgo.DialogClientSession
	invite     *sip.Request
	info       sipstage.CallInfo
	username   string
	password   string
	unregister func()
	forget     func() // set once answered; see Server.establish
	srv        *Server
	closeOnce  sync.Once
}

// Info implements port.OutboundDialog.
func (d *OutDialog) Info() sipstage.CallInfo { return d.info }

// WaitAnswer implements port.OutboundDialog.
func (d *OutDialog) WaitAnswer(ctx context.Context, onProgress func(code int, reason string, sdp []byte)) ([]byte, error) {
	err := d.dlg.WaitAnswer(ctx, sipgo.AnswerOptions{
		Username: d.username,
		Password: d.password,
		OnResponse: func(res *sip.Response) error {
			if res.IsProvisional() {
				onProgress(res.StatusCode, res.Reason, sdpBody(res))
			}
			return nil
		},
	})
	var rejected *sipgo.ErrDialogResponse
	if errors.As(err, &rejected) {
		return nil, &port.RejectedError{Code: rejected.Res.StatusCode, Reason: rejected.Res.Reason}
	}
	if err != nil {
		return nil, fmt.Errorf("sip: wait answer: %w", err)
	}
	d.forget = d.srv.establish(roleUAC, d.dlg.ID, &d.handlers)
	return d.dlg.InviteResponse.Body(), nil
}

// Ack implements port.OutboundDialog.
func (d *OutDialog) Ack(ctx context.Context) error {
	if err := d.dlg.Ack(ctx); err != nil {
		return fmt.Errorf("sip: ack: %w", err)
	}
	return nil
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
