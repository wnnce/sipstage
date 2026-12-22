package engine

import (
	"context"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/wnnce/sipstage/internal/eventlog"
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Session is one use of the platform. Its lifetime is its ctx: cancelling it
// ends every call, releases every number and closes the event log.
type Session struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}

	id        string
	principal Principal
	opts      sipstage.SessionOptions
	epoch     time.Time
	engine    *Engine
	events    *eventlog.Log

	mu    sync.Mutex
	calls map[string]*Call

	// mediaCall is the call that currently has media; at most one per session
	// so the WebSocket audio stream is unambiguous.
	mediaCall atomic.Pointer[Call]
}

var _ sipstage.Session = (*Session)(nil)

func newSession(e *Engine, id string, p Principal, opts sipstage.SessionOptions) *Session {
	ctx, cancel := context.WithCancelCause(e.ctx)
	ctx = logging.WithAttrs(ctx, slog.String("session_id", id), slog.String("owner", p.Name))
	s := &Session{
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		id:        id,
		principal: p,
		opts:      opts,
		epoch:     time.Now(),
		engine:    e,
		events:    eventlog.New(e.cfg.Calls.EventBuffer),
		calls:     make(map[string]*Call),
	}
	e.wg.Go(s.waitClose)
	return s
}

// ID implements sipstage.Session.
func (s *Session) ID() string { return s.id }

// Owner returns the principal name.
func (s *Session) Owner() string { return s.principal.Name }

// Options returns the effective session options.
func (s *Session) Options() sipstage.SessionOptions { return s.opts }

// Done implements sipstage.Session.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close implements sipstage.Session.
func (s *Session) Close() error {
	s.CloseWithCause(errSessionClosed)
	return nil
}

// CloseWithCause ends the session and waits for its teardown.
func (s *Session) CloseWithCause(cause error) {
	s.cancel(cause)
	<-s.done
}

// Reserve implements sipstage.Session.
func (s *Session) Reserve(_ context.Context, req sipstage.ReserveRequest) (sipstage.Reservation, error) {
	if s.ctx.Err() != nil {
		return sipstage.Reservation{}, sipstage.ErrSessionClosed
	}
	r, expired, err := s.engine.numbers.reserve(s.id, req, s.principal.allows)
	s.engine.notifyExpired(expired)
	if err != nil {
		s.log().WarnContext(s.ctx, "reserve failed", "requested", req.Number, "err", err)
		return sipstage.Reservation{}, err
	}
	s.log().InfoContext(s.ctx, "number reserved",
		"number", r.Number, "expires_at", r.ExpiresAt, "max_calls", r.MaxCalls, "specific", req.Number != "")
	s.emit(&sipstage.NumberReserved{EventHeader: sipstage.EventHeader{At: s.now()}, Reservation: r})
	return r, nil
}

// Release implements sipstage.Session.
func (s *Session) Release(_ context.Context, number string) error {
	if err := s.engine.numbers.release(number, s.id); err != nil {
		return err
	}
	s.log().InfoContext(s.ctx, "number released", "number", number)
	s.emit(&sipstage.NumberReleased{
		EventHeader: sipstage.EventHeader{At: s.now()},
		Number:      number,
		Reason:      sipstage.ReleaseRequested,
	})
	return nil
}

// Events implements sipstage.Session.
func (s *Session) Events(ctx context.Context, afterSeq uint64) iter.Seq[sipstage.Event] {
	return s.events.Subscribe(ctx, afterSeq)
}

// Call implements sipstage.Session.
func (s *Session) Call(id string) (sipstage.Call, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.calls[id]
	return c, ok
}

// MediaCall returns the call that currently has media, if any.
func (s *Session) MediaCall() (sipstage.Call, bool) {
	if c := s.mediaCall.Load(); c != nil {
		return c, true
	}
	return nil, false
}

// newCall registers and starts the call of an inbound dialog.
func (s *Session) newCall(d port.InboundDialog, info sipstage.CallInfo) (*Call, error) {
	c := newCall(s, d, info)
	if err := s.addCall(c); err != nil {
		c.cancel(err)
		return nil, err
	}
	c.start(&sipstage.CallIncoming{EventHeader: sipstage.EventHeader{At: s.now(), CallID: c.id}, CallInfo: c.info})
	return c, nil
}

// addCall registers a call unless the session is closing.
func (s *Session) addCall(c *Call) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return sipstage.ErrSessionClosed
	}
	s.calls[c.id] = c
	return nil
}

// abandon forgets a registered call that never started: it emitted nothing
// and has no loop, so its end is only signalled.
func (s *Session) abandon(c *Call, cause error) {
	s.removeCall(c.id)
	c.cancel(cause)
	close(c.done)
}

// removeCall forgets an ended call so long-lived sessions do not grow.
func (s *Session) removeCall(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.calls, id)
}

// emit appends e to the event log and queues it for the observer.
func (s *Session) emit(e sipstage.Event) {
	if !s.events.Append(e) {
		return
	}
	if o := s.engine.observer; o != nil {
		o.push(s.principal.Name, s.id, e)
	}
}

// now returns the session-relative time.
func (s *Session) now() time.Duration { return time.Since(s.epoch) }

func (s *Session) log() *slog.Logger { return s.engine.log }

// waitClose tears the session down once its ctx is cancelled. Order matters:
// calls end first (their call.ended events must reach the log), then numbers
// are released, then the log is closed.
func (s *Session) waitClose() {
	<-s.ctx.Done()

	s.mu.Lock()
	calls := slices.Collect(maps.Values(s.calls))
	s.mu.Unlock()
	for _, c := range calls {
		<-c.Done()
	}

	released := s.engine.numbers.releaseSession(s.id)
	if len(released) > 0 {
		s.log().InfoContext(s.ctx, "numbers released with the session", "numbers", released)
	}
	for _, number := range released {
		s.emit(&sipstage.NumberReleased{
			EventHeader: sipstage.EventHeader{At: s.now()},
			Number:      number,
			Reason:      sipstage.ReleaseClosed,
		})
	}
	regs := s.engine.registrations.removeSession(s.id)
	if len(regs) > 0 {
		unregCtx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), byeTimeout)
		for _, r := range regs {
			_ = r.handle.Unregister(unregCtx)
			s.emit(&sipstage.RegistrationEnded{
				EventHeader: sipstage.EventHeader{At: s.now()},
				ID:          r.info.ID,
				AOR:         r.info.AOR,
				Reason:      sipstage.ReleaseClosed,
			})
		}
		cancel()
	}
	s.events.Close()
	s.engine.removeSession(s.id)
	s.log().InfoContext(s.ctx, "session closed",
		"cause", context.Cause(s.ctx).Error(), "calls", len(calls), "duration", s.now().Round(time.Millisecond))
	close(s.done)
}
