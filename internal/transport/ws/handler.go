// Package ws serves the sipstage WebSocket protocol (docs/protocol.md) with
// gws. One connection carries one session: commands in, events and audio out.
package ws

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxzan/gws"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const (
	// maxFrameSize bounds an incoming message (an audio frame is under 1 KiB).
	maxFrameSize = 1 << 20
	// commandQueue bounds commands waiting for the command loop.
	commandQueue = 256
)

// timeouts keep a connection honest.
type timeouts struct {
	// ping is how often the server pings.
	ping time.Duration
	// read closes a connection that sent nothing (frame, ping or pong) for
	// this long.
	read time.Duration
	// write bounds one write; a client that stops reading is dropped.
	write time.Duration
}

var defaultTimeouts = timeouts{ping: 20 * time.Second, read: 60 * time.Second, write: 10 * time.Second}

// PrincipalFunc returns the authenticated principal of a request.
type PrincipalFunc func(*http.Request) (engine.Principal, bool)

// Platform is what the WebSocket layer needs from the engine.
type Platform interface {
	// Open starts a session owned by p.
	Open(ctx context.Context, p engine.Principal, opts sipstage.SessionOptions) (Session, error)
	// Session finds an open session, for session.resume.
	Session(id string) (Session, bool)
}

// Session is a platform session as the WebSocket layer uses it.
type Session interface {
	sipstage.Session
	// Owner is the name of the principal that opened the session.
	Owner() string
	// Options are the effective session options.
	Options() sipstage.SessionOptions
	// MediaCall is the call whose audio the connection streams, if any.
	MediaCall() (sipstage.Call, bool)
}

// Handler upgrades HTTP requests to sipstage WebSocket connections and keeps
// track of which connection a session is attached to.
type Handler struct {
	platform  Platform
	principal PrincipalFunc
	log       *slog.Logger
	timeouts  timeouts

	mu       sync.Mutex
	bindings map[string]*binding // by session ID

	connections atomic.Int64
}

// binding attaches a session to a connection, or holds it while detached.
type binding struct {
	conn   *conn
	detach *time.Timer
}

// New returns a handler serving sessions of platform.
func New(platform Platform, principal PrincipalFunc, log *slog.Logger) *Handler {
	return &Handler{platform: platform, principal: principal, log: log, timeouts: defaultTimeouts, bindings: make(map[string]*binding)}
}

// Connections returns the number of open connections.
func (h *Handler) Connections() int64 { return h.connections.Load() }

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c := newConn(h, p, r.RemoteAddr)
	up := gws.NewUpgrader(c, &gws.ServerOption{
		SubProtocols:       []string{protocol.Subprotocol},
		ReadMaxPayloadSize: maxFrameSize,
		HandshakeTimeout:   5 * time.Second,
	})
	socket, err := up.Upgrade(w, r)
	if err != nil {
		h.log.WarnContext(c.ctx, "websocket upgrade failed", "err", err)
		return
	}
	if socket.SubProtocol() != protocol.Subprotocol {
		h.log.WarnContext(c.ctx, "websocket without the sipstage subprotocol", "subprotocol", socket.SubProtocol())
		_ = socket.WriteClose(1002, []byte("subprotocol "+protocol.Subprotocol+" required"))
		return
	}
	go socket.ReadLoop()
}

// bind attaches s to c. A session is attached to one connection at a time;
// the newest one wins.
func (h *Handler) bind(s Session, c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, known := h.bindings[s.ID()]
	if known && b.conn != nil {
		// The owner is back on a new connection while the old one looks
		// alive: after a network failure it can take the read timeout to
		// notice. The new connection takes over.
		h.log.InfoContext(c.ctx, "session taken over by a new connection", "session_id", s.ID())
		b.conn.drop()
	}
	if known && b.detach != nil {
		b.detach.Stop()
	}
	h.bindings[s.ID()] = &binding{conn: c}
	if !known {
		go func() {
			<-s.Done()
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.bindings, s.ID())
		}()
	}
}

// release is called when c closes. The session is kept for its
// DetachTimeout so the consumer can resume, otherwise closed.
func (h *Handler) release(s Session, c *conn) {
	timeout := s.Options().DetachTimeout
	h.mu.Lock()
	b, ok := h.bindings[s.ID()]
	if !ok || b.conn != c {
		h.mu.Unlock()
		return
	}
	b.conn = nil
	if timeout > 0 {
		b.detach = time.AfterFunc(timeout, func() {
			h.log.InfoContext(c.ctx, "detached session not resumed, closing", "session_id", s.ID(), "after", timeout)
			_ = s.Close()
		})
	}
	h.mu.Unlock()

	if timeout > 0 {
		h.log.InfoContext(c.ctx, "session detached", "session_id", s.ID(), "resume_within", timeout)
		return
	}
	_ = s.Close()
}
