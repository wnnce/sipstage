// Package engine implements the platform core: sessions, number routing,
// call state machines and per-session event logs. It reaches SIP, media and
// storage only through the interfaces of package port.
package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Config tunes the engine.
type Config struct {
	Numbers NumbersConfig
	Calls   CallsConfig
	// SRTP is the SRTP mode of each SIP transport. Transports that are not
	// listed use sipstage.SRTPOff.
	SRTP map[string]sipstage.SRTPMode
}

// srtpMode returns the configured mode for a transport.
func (c Config) srtpMode(transport string) sipstage.SRTPMode {
	return cmp.Or(c.SRTP[transport], sipstage.SRTPOff)
}

// CallsConfig tunes call and session behaviour.
type CallsConfig struct {
	// MaxDuration hangs up calls that last longer, protecting resources.
	MaxDuration time.Duration
	// MediaTimeout is the default for SessionOptions.MediaTimeout.
	MediaTimeout time.Duration
	// StatsInterval is how often media.stats is emitted.
	StatsInterval time.Duration
	// RTCPInterval is how often RTCP sender reports are sent.
	RTCPInterval time.Duration
	// EventBuffer is the per-session event ring size.
	EventBuffer int
	// FrameBuffer is the per-call downlink frame queue length.
	FrameBuffer int
	// RecordingRetention is the default retention of recordings.
	RecordingRetention time.Duration
}

// DefaultCallsConfig returns production defaults.
func DefaultCallsConfig() CallsConfig {
	return CallsConfig{
		MaxDuration:        time.Hour,
		MediaTimeout:       10 * time.Second,
		StatsInterval:      5 * time.Second,
		RTCPInterval:       5 * time.Second,
		EventBuffer:        4096,
		FrameBuffer:        50,
		RecordingRetention: 24 * time.Hour,
	}
}

// Validate reports configuration errors.
func (c CallsConfig) Validate() error {
	if c.MaxDuration <= 0 || c.MediaTimeout <= 0 || c.StatsInterval <= 0 || c.RTCPInterval <= 0 || c.RecordingRetention <= 0 {
		return fmt.Errorf("engine: calls durations must be positive")
	}
	if c.EventBuffer < 16 || c.FrameBuffer < 1 {
		return fmt.Errorf("engine: calls.event_buffer must be >= 16 and calls.frame_buffer >= 1")
	}
	return nil
}

// Principal is the authenticated owner of a session.
type Principal struct {
	Name string
	// Numbers lists the patterns the owner may reserve ("*", "9*", "5550100").
	Numbers []string
	// DialTargets lists the hosts the owner may call ("*", "198.51.100.187", "10.*").
	DialTargets []string
}

func (p Principal) allows(number string) bool {
	return slices.ContainsFunc(p.Numbers, func(pattern string) bool { return matchNumber(pattern, number) })
}

func (p Principal) mayDial(host string) bool {
	return slices.ContainsFunc(p.DialTargets, func(pattern string) bool { return matchNumber(pattern, host) })
}

// Engine owns all sessions. Its lifetime is its ctx.
type Engine struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup

	cfg           Config
	deps          Deps
	log           *slog.Logger
	numbers       *numberTable
	registrations *regTable
	observer      *observerFeed // nil without an observer

	mu       sync.Mutex
	sessions map[string]*Session

	callsActive     atomic.Int64
	callsTotal      atomic.Uint64
	unexpectedCalls atomic.Uint64
	callsEnded      map[string]*atomic.Uint64 // by cause; keys fixed at construction
}

// New starts an engine bound to ctx.
func New(ctx context.Context, cfg Config, deps Deps) (*Engine, error) {
	if err := cfg.Numbers.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.Calls.Validate(); err != nil {
		return nil, err
	}
	if deps.Media == nil {
		return nil, fmt.Errorf("engine: media factory is required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	e := &Engine{
		ctx:           ctx,
		cancel:        cancel,
		cfg:           cfg,
		deps:          deps,
		log:           deps.Logger,
		numbers:       newNumberTable(cfg.Numbers),
		registrations: newRegTable(),
		sessions:      make(map[string]*Session),
		callsEnded:    make(map[string]*atomic.Uint64),
	}
	for _, cause := range allCauses {
		e.callsEnded[cause] = new(atomic.Uint64)
	}
	if deps.Observer != nil {
		e.observer = newObserverFeed(deps.Observer)
	}
	e.wg.Go(e.expireNumbers)
	return e, nil
}

// Open creates a session owned by p.
func (e *Engine) Open(ctx context.Context, p Principal, opts sipstage.SessionOptions) (*Session, error) {
	if err := opts.Audio.ValidateDownlink(); err != nil {
		return nil, fmt.Errorf("engine: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	if opts.Audio == "" {
		opts.Audio = sipstage.AudioPCM8k
	}
	codecs, err := sipstage.NormalizeCodecs(opts.Codecs, opts.Audio)
	if err != nil {
		return nil, fmt.Errorf("engine: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	opts.Codecs = codecs
	if opts.MediaTimeout <= 0 {
		opts.MediaTimeout = e.cfg.Calls.MediaTimeout
	}
	if u := opts.Unattended; u.After > 0 && (u.Code < 300 || u.Code > 699) {
		return nil, fmt.Errorf("engine: unattended.code %d: %w", u.Code, sipstage.ErrInvalidArgument)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ctx.Err(); err != nil {
		return nil, fmt.Errorf("engine: open session: %w", sipstage.ErrSessionClosed)
	}
	s := newSession(e, newID("s"), p, opts)
	e.sessions[s.id] = s
	e.log.InfoContext(s.ctx, "session opened",
		"audio", opts.Audio, "codecs", opts.Codecs, "sip_trace", opts.SIPTrace, "labels", opts.Labels)
	return s, nil
}

// Session returns an open session by ID.
func (e *Engine) Session(id string) (*Session, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.sessions[id]
	return s, ok
}

func (e *Engine) removeSession(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.sessions, id)
}

// HandleInvite routes an inbound INVITE by its dialled number and blocks
// until the resulting call ends and its SIP work is done. Unknown numbers
// get 404.
func (e *Engine) HandleInvite(d port.InboundDialog) {
	info := d.Info()
	ctx := logging.WithAttrs(e.ctx,
		slog.String("number", info.Number), slog.String("sip_call_id", info.SIPCallID))

	sessionID, attempt, ok := e.registrations.routeContact(info.Number)
	exhausted := false
	if !ok {
		sessionID, attempt, exhausted, ok = e.numbers.route(info.Number)
	}
	if !ok {
		sessionID, attempt, ok = e.registrations.routeAORUser(info.Number)
	}
	if !ok {
		e.unexpectedCalls.Add(1)
		e.log.WarnContext(ctx, "unexpected call: number not reserved",
			"from", info.From, "source", info.Source.String())
		e.respond(ctx, d, 404, "Not Found")
		return
	}
	s, ok := e.Session(sessionID)
	if !ok {
		e.log.WarnContext(ctx, "call for a closing session", "session_id", sessionID)
		e.respond(ctx, d, 480, "Temporarily Unavailable")
		return
	}
	if exhausted {
		s.emit(&sipstage.NumberReleased{
			EventHeader: sipstage.EventHeader{At: s.now()},
			Number:      info.Number,
			Reason:      sipstage.ReleaseExhausted,
		})
	}

	info.Attempt = attempt
	c, err := s.newCall(d, info)
	if err != nil {
		e.log.WarnContext(ctx, "call rejected: session closing", "session_id", sessionID, "err", err)
		e.respond(ctx, d, 480, "Temporarily Unavailable")
		return
	}
	<-c.Done()
	c.sip.Wait()
}

func (e *Engine) respond(ctx context.Context, d port.InboundDialog, code int, reason string) {
	if err := d.Respond(code, reason, nil); err != nil {
		e.log.WarnContext(ctx, "respond failed", "code", code, "err", err)
	}
}

// expireNumbers removes reservations past their TTL once a second.
func (e *Engine) expireNumbers() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
			e.notifyExpired(e.numbers.expire())
		}
	}
}

// notifyExpired tells the holders of expired reservations, wherever the
// expiry was noticed.
func (e *Engine) notifyExpired(expired []reservation) {
	for _, r := range expired {
		if s, ok := e.Session(r.sessionID); ok {
			s.log().InfoContext(s.ctx, "number expired", "number", r.Number)
			s.emit(&sipstage.NumberReleased{
				EventHeader: sipstage.EventHeader{At: s.now()},
				Number:      r.Number,
				Reason:      sipstage.ReleaseExpired,
			})
		}
	}
}

// Close ends every session and waits for them.
func (e *Engine) Close() {
	e.cancel(errShutdown)
	e.mu.Lock()
	sessions := slices.Collect(maps.Values(e.sessions))
	e.mu.Unlock()
	for _, s := range sessions {
		<-s.Done()
	}
	e.wg.Wait()
	if e.observer != nil {
		e.observer.close() // every session is gone: nothing emits any more
	}
}

// NumberInfo is a reservation with the session that holds it.
type NumberInfo struct {
	sipstage.Reservation
	SessionID string
}

// Reservations lists the live reservations of owner's sessions, by number.
func (e *Engine) Reservations(owner string) []NumberInfo {
	var out []NumberInfo
	for _, r := range e.numbers.list() {
		if s, ok := e.Session(r.sessionID); ok && s.Owner() == owner {
			out = append(out, NumberInfo{Reservation: r.Reservation, SessionID: r.sessionID})
		}
	}
	slices.SortFunc(out, func(a, b NumberInfo) int { return strings.Compare(a.Number, b.Number) })
	return out
}

// Stats is a snapshot of engine counters.
type Stats struct {
	SessionsActive  int
	NumbersActive   int
	CallsActive     int64
	CallsTotal      uint64
	UnexpectedCalls uint64
	CallsEnded      map[string]uint64
	// ObserverDropped counts events the observer never got: its backlog
	// was full.
	ObserverDropped uint64
}

// Stats returns current counters.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	sessions := len(e.sessions)
	e.mu.Unlock()
	ended := make(map[string]uint64, len(e.callsEnded))
	for cause, n := range e.callsEnded {
		ended[cause] = n.Load()
	}
	var dropped uint64
	if e.observer != nil {
		dropped = e.observer.dropped.Load()
	}
	return Stats{
		ObserverDropped: dropped,
		SessionsActive:  sessions,
		NumbersActive:   e.numbers.len(),
		CallsActive:     e.callsActive.Load(),
		CallsTotal:      e.callsTotal.Load(),
		UnexpectedCalls: e.unexpectedCalls.Load(),
		CallsEnded:      ended,
	}
}

// newID returns a random identifier such as "s_3HWZ…".
func newID(prefix string) string {
	return prefix + "_" + rand.Text()[:16]
}
