// Package sip wraps sipgo: it listens for SIP over UDP, TCP and TLS, filters
// sources, turns each INVITE into a Dialog for the engine, places outbound
// calls, and traces raw messages per dialog. sipgo types do not leave this
// package.
package sip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// InviteHandler handles one inbound dialog and returns when the call is over.
type InviteHandler func(*Dialog)

// Server is a SIP user agent on one or more transports. Its lifetime is the
// ctx passed to Start. It can place calls (Dial) once started; inbound calls
// go to the handler given to Start.
type Server struct {
	cfg Config
	log *slog.Logger
	// handler is set by Start before any request can arrive.
	handler InviteHandler

	ua  *sipgo.UserAgent
	srv *sipgo.Server
	// transports is set by Start and not changed afterwards.
	transports atomic.Pointer[[]*transport]
	// established maps role-prefixed sipgo dialog IDs to answered dialogs
	// (*handlers); see establish.
	established sync.Map

	ready   atomic.Bool
	dropped atomic.Uint64
	invites atomic.Uint64
	stray   atomic.Uint64
}

// New builds a server. Call Start to listen.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "sipstage"
	}
	uaOpts := []sipgo.UserAgentOption{sipgo.WithUserAgent(cfg.UserAgent)}
	for _, t := range cfg.Transports {
		if t.Transport != sipstage.TransportTLS {
			continue
		}
		conf, err := t.clientTLS()
		if err != nil {
			return nil, err
		}
		uaOpts = append(uaOpts, sipgo.WithUserAgenTLSConfig(conf))
	}
	ua, err := sipgo.NewUA(uaOpts...)
	if err != nil {
		return nil, fmt.Errorf("sip: create user agent: %w", err)
	}
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(log))
	if err != nil {
		return nil, fmt.Errorf("sip: create server: %w", err)
	}
	s := &Server{cfg: cfg, log: log, ua: ua, srv: srv}

	srv.OnInvite(s.guard(s.onInvite))
	srv.OnAck(s.guard(s.onAck))
	srv.OnBye(s.guard(s.onBye))
	srv.OnUpdate(s.guard(s.onReoffer))
	srv.OnOptions(s.guard(s.onOptions))
	srv.OnInfo(s.guard(s.onInfo))
	srv.OnNoRoute(s.guard(s.onNoRoute))
	return s, nil
}

// Start binds every transport and serves in the background until ctx is
// done; every inbound INVITE goes to handler.
func (s *Server) Start(ctx context.Context, handler InviteHandler) error {
	if handler == nil {
		return errors.New("sip: an invite handler is required")
	}
	s.handler = handler
	var all []*transport
	closeAll := func() {
		for _, t := range all {
			_ = t.socket.close()
		}
	}
	for _, cfg := range s.cfg.Transports {
		sock, err := listeners[cfg.Transport](ctx, s, cfg)
		if err != nil {
			closeAll()
			return err
		}
		t, err := s.newTransport(cfg.Transport, sock)
		if err != nil {
			_ = sock.close()
			closeAll()
			return err
		}
		all = append(all, t)
		if cfg.SkipVerify {
			s.log.WarnContext(ctx, "tls certificates of dialed servers are not verified (sip skip_verify)")
		}
	}
	s.transports.Store(&all)

	if len(s.cfg.AllowedSources) == 0 {
		s.log.WarnContext(ctx, "sip accepts requests from any source; set sip.allowed_sources in production")
	}
	for _, t := range all {
		s.log.InfoContext(ctx, "sip listening", "transport", t.name, "addr", t.addr.String(),
			"public", t.public.String(), "allowed_sources", s.cfg.AllowedSources)
		go func() {
			if err := t.socket.serve(); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				s.log.ErrorContext(ctx, "sip server stopped", "transport", t.name, "err", err)
			}
		}()
	}
	context.AfterFunc(ctx, func() {
		s.ready.Store(false)
		closeAll()
	})
	if err := waitServing(ctx, all); err != nil {
		closeAll()
		return err
	}
	s.ready.Store(true)
	return nil
}

// serveTimeout bounds how long the sockets may take to start serving.
const serveTimeout = 2 * time.Second

// waitServing waits until every socket is registered with the SIP stack,
// so that a call placed right after Start uses it. sipgo registers a UDP
// socket from its serve goroutine and offers no hook for it, so this polls.
func waitServing(ctx context.Context, all []*transport) error {
	ctx, cancel := context.WithTimeout(ctx, serveTimeout)
	defer cancel()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for _, t := range all {
		for t.socket.ready != nil && !t.socket.ready() {
			select {
			case <-ctx.Done():
				return fmt.Errorf("sip: %s socket not serving: %w", t.name, context.Cause(ctx))
			case <-tick.C:
			}
		}
	}
	return nil
}

// Ready reports whether the listeners are serving.
func (s *Server) Ready() bool { return s.ready.Load() }

// Addr returns the bound address of a transport, valid after Start. It is
// the zero value if the server does not listen on that transport.
func (s *Server) Addr(transport string) netip.AddrPort {
	if t := s.transport(transport); t != nil {
		return t.addr
	}
	return netip.AddrPort{}
}

// transport returns the listener for a transport name in any case, or nil.
func (s *Server) transport(name string) *transport {
	name = strings.ToLower(name)
	for _, t := range s.all() {
		if t.name == name {
			return t
		}
	}
	return nil
}

func (s *Server) all() []*transport {
	if p := s.transports.Load(); p != nil {
		return *p
	}
	return nil
}

// ownsSocket implements socketOwner.
func (s *Server) ownsSocket(traceName, laddr, raddr string) bool {
	return slices.ContainsFunc(s.all(), func(t *transport) bool {
		return t.socket.traceName == traceName && t.socket.owns(laddr, raddr)
	})
}

// Stats is a snapshot of SIP counters.
type Stats struct {
	Invites uint64
	// Dropped counts requests from sources outside AllowedSources.
	Dropped uint64
	// Stray counts in-dialog requests that matched no dialog.
	Stray uint64
}

// Stats returns current counters.
func (s *Server) Stats() Stats {
	return Stats{Invites: s.invites.Load(), Dropped: s.dropped.Load(), Stray: s.stray.Load()}
}

// guard drops requests from sources that are not allowed. Scanners on the
// public internet probe SIP ports constantly, so drops log at debug level.
func (s *Server) guard(h sipgo.RequestHandler) sipgo.RequestHandler {
	return func(req *sip.Request, tx sip.ServerTransaction) {
		if s.allowed(req.Source()) {
			h(req, tx)
			return
		}
		s.dropped.Add(1)
		s.log.Debug("sip request from disallowed source dropped",
			"method", req.Method.String(), "source", req.Source())
	}
}

func (s *Server) allowed(source string) bool {
	if len(s.cfg.AllowedSources) == 0 {
		return true
	}
	ap, err := netip.ParseAddrPort(source)
	if err != nil {
		return false
	}
	addr := ap.Addr().Unmap()
	return slices.ContainsFunc(s.cfg.AllowedSources, func(p netip.Prefix) bool { return p.Contains(addr) })
}

func (s *Server) onInvite(req *sip.Request, tx sip.ServerTransaction) {
	if isInDialog(req) {
		s.onReoffer(req, tx)
		return
	}
	s.invites.Add(1)
	ctx := logging.WithAttrs(context.Background(),
		slog.String("sip_call_id", callID(req)), slog.String("source", req.Source()))
	if requires(req, "100rel") {
		// Reliable provisional responses (PRACK) are not implemented
		// (docs/protocol.md), so a caller that insists on them is refused.
		res := sip.NewResponseFromRequest(req, 420, "Bad Extension", nil)
		res.AppendHeader(sip.NewHeader("Unsupported", "100rel"))
		if err := tx.Respond(res); err != nil {
			s.log.WarnContext(ctx, "send response failed", "code", 420, "err", err)
		}
		s.log.InfoContext(ctx, "INVITE requires 100rel, refused")
		return
	}
	timerSpec, tooSmall := negotiateUAS(req, s.cfg)
	if tooSmall > 0 {
		res := sip.NewResponseFromRequest(req, 422, "Session Interval Too Small", nil)
		res.AppendHeader(sip.NewHeader("Min-SE", strconv.FormatUint(uint64(durationSeconds(tooSmall)), 10)))
		if err := tx.Respond(res); err != nil {
			s.log.WarnContext(ctx, "send response failed", "code", 422, "err", err)
		}
		s.log.InfoContext(ctx, "INVITE Session-Expires too small, replied 422", "min_se", tooSmall)
		return
	}
	t := s.transport(req.Transport())
	if t == nil { // cannot happen: the request arrived on one of ours
		s.reply(ctx, req, tx, 500, "Server Internal Error")
		return
	}
	dlg, err := t.dialogs.ReadInvite(req, tx)
	if err != nil {
		s.log.WarnContext(ctx, "invalid INVITE", "err", err)
		s.reply(ctx, req, tx, 400, "Bad Request")
		return
	}
	defer func() { _ = dlg.Close() }()

	d := newDialog(req, dlg, s.cfg, timerSpec, s.log)
	unregister := traces.register(d.info.SIPCallID, s, &d.traceBuffer)
	defer unregister()
	defer s.establish(roleUAS, dlg.ID, &d.handlers)()

	s.log.DebugContext(ctx, "INVITE received", "request_uri", req.Recipient.String())
	s.handler(d)
}

func (s *Server) onAck(req *sip.Request, tx sip.ServerTransaction) {
	for _, t := range s.all() {
		if err := t.dialogs.ReadAck(req, tx); !errors.Is(err, sipgo.ErrDialogDoesNotExists) {
			if err != nil {
				s.log.Debug("ACK not accepted", "sip_call_id", callID(req), "err", err)
			}
			return
		}
	}
	s.log.Debug("ACK matched no dialog", "sip_call_id", callID(req))
}

func (s *Server) onBye(req *sip.Request, tx sip.ServerTransaction) {
	ctx := logging.With(context.Background(), "sip_call_id", callID(req))
	if err := s.readBye(req, tx); err != nil {
		s.stray.Add(1)
		s.log.InfoContext(ctx, "BYE matched no dialog", "err", err)
		s.reply(ctx, req, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	s.log.DebugContext(ctx, "BYE received")
}

// readBye hands a BYE to its dialog, whichever transport and direction the
// dialog was set up with.
func (s *Server) readBye(req *sip.Request, tx sip.ServerTransaction) error {
	for _, t := range s.all() {
		if err := t.dialogs.ReadBye(req, tx); !errors.Is(err, sipgo.ErrDialogDoesNotExists) {
			return err
		}
		if err := t.clientDialogs.ReadBye(req, tx); !errors.Is(err, sipgo.ErrDialogDoesNotExists) {
			return err
		}
	}
	return sipgo.ErrDialogDoesNotExists
}

func (s *Server) onOptions(req *sip.Request, tx sip.ServerTransaction) {
	s.reply(context.Background(), req, tx, 200, "OK")
}

func (s *Server) onNoRoute(req *sip.Request, tx sip.ServerTransaction) {
	ctx := requestContext(req)
	if isInDialog(req) {
		h, ok := s.inDialog(ctx, req, tx)
		if !ok {
			return
		}
		if req.Method == sip.REFER {
			s.onRefer(ctx, req, tx, h)
			return
		}
		s.handleInDialogRequest(ctx, req, tx, h)
		return
	}
	s.log.InfoContext(ctx, "unsupported SIP method", "method", req.Method.String())
	s.reply(ctx, req, tx, 405, "Method Not Allowed")
}

func (s *Server) reply(ctx context.Context, req *sip.Request, tx sip.ServerTransaction, code int, reason string) {
	if err := tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil)); err != nil {
		s.log.WarnContext(ctx, "send response failed", "code", code, "err", err)
	}
}

func callID(req *sip.Request) string {
	if h := req.CallID(); h != nil {
		return h.Value()
	}
	return ""
}

// requires reports whether a request lists ext in a Require header.
func requires(req *sip.Request, ext string) bool {
	for _, h := range req.GetHeaders("Require") {
		for opt := range strings.SplitSeq(h.Value(), ",") {
			if strings.EqualFold(strings.TrimSpace(opt), ext) {
				return true
			}
		}
	}
	return false
}
