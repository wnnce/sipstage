package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

type activeReg struct {
	info      sipstage.Registration
	aorUser   string
	sessionID string
	handle    port.Registration
	calls     int
}

// regTable tracks active SIP registrations and routes inbound INVITEs for
// their contacts to the owning session.
type regTable struct {
	mu        sync.Mutex
	byID      map[string]*activeReg
	byContact map[string]*activeReg
}

func newRegTable() *regTable {
	return &regTable{
		byID:      make(map[string]*activeReg),
		byContact: make(map[string]*activeReg),
	}
}

func (t *regTable) add(r *activeReg) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byID[r.info.ID] = r
	t.byContact[r.info.ContactUser] = r
}

func (t *regTable) update(id string, expires time.Duration, expiresAt time.Time) (sipstage.Registration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.byID[id]
	if !ok {
		return sipstage.Registration{}, false
	}
	r.info.Expires = expires
	r.info.ExpiresAt = expiresAt
	return r.info, true
}

func (t *regTable) remove(id, sessionID string) (*activeReg, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.byID[id]
	if !ok || r.sessionID != sessionID {
		return nil, fmt.Errorf("engine: registration %s: %w", id, sipstage.ErrNotFound)
	}
	delete(t.byID, id)
	delete(t.byContact, r.info.ContactUser)
	return r, nil
}

func (t *regTable) removeSession(sessionID string) []*activeReg {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*activeReg
	for id, r := range t.byID {
		if r.sessionID == sessionID {
			delete(t.byID, id)
			delete(t.byContact, r.info.ContactUser)
			out = append(out, r)
		}
	}
	return out
}

// routeContact matches an inbound INVITE addressed to a registration's unique Contact user.
func (t *regTable) routeContact(user string) (sessionID string, attempt int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, found := t.byContact[user]
	if !found {
		return "", 0, false
	}
	r.calls++
	return r.sessionID, r.calls, true
}

// routeAORUser matches an inbound INVITE addressed to an AOR's user when a
// registrar sends the AOR user instead of the registered Contact user.
// Returns false if ambiguous across multiple registrations.
func (t *regTable) routeAORUser(user string) (sessionID string, attempt int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var match *activeReg
	for _, r := range t.byID {
		if r.aorUser == user {
			if match != nil {
				return "", 0, false
			}
			match = r
		}
	}
	if match == nil {
		return "", 0, false
	}
	match.calls++
	return match.sessionID, match.calls, true
}

// Register implements sipstage.Session.
func (s *Session) Register(ctx context.Context, req sipstage.RegisterRequest) (sipstage.Registration, error) {
	if s.ctx.Err() != nil {
		return sipstage.Registration{}, sipstage.ErrSessionClosed
	}
	reg := s.engine.deps.Registrar
	if reg == nil {
		return sipstage.Registration{}, fmt.Errorf("engine: registration is not configured: %w", sipstage.ErrInvalidArgument)
	}
	target, err := reg.RegisterTarget(req)
	if err != nil {
		return sipstage.Registration{}, fmt.Errorf("engine: %w", err)
	}
	if !s.principal.mayDial(target.Host) {
		s.log().WarnContext(s.ctx, "register target not allowed", "aor", req.AOR, "host", target.Host)
		return sipstage.Registration{}, fmt.Errorf("engine: register %s: %w", target.Host, sipstage.ErrDialForbidden)
	}

	id := newID("r")
	contactUser := id
	aorUser := extractAORUser(req.AOR)

	handle, res, err := reg.Register(s.ctx, ctx, port.RegistrationOptions{
		ID:          id,
		ContactUser: contactUser,
		Request:     req,
		OnActive: func(expires time.Duration, expiresAt time.Time) {
			if info, ok := s.engine.registrations.update(id, expires, expiresAt); ok {
				s.emit(&sipstage.RegistrationActive{
					EventHeader:  sipstage.EventHeader{At: s.now()},
					Registration: info,
				})
			}
		},
		OnFailed: func(code int, reason, errMsg string) {
			s.log().WarnContext(s.ctx, "registration refresh failed",
				"registration_id", id, "aor", req.AOR, "code", code, "err", errMsg)
			s.emit(&sipstage.RegistrationFailed{
				EventHeader: sipstage.EventHeader{At: s.now()},
				ID:          id,
				AOR:         req.AOR,
				Code:        code,
				Reason:      reason,
				Error:       errMsg,
			})
		},
	})
	if err != nil {
		var rej *port.RejectedError
		if errors.As(err, &rej) {
			return sipstage.Registration{}, fmt.Errorf("engine: register %s: %w", req.AOR, err)
		}
		return sipstage.Registration{}, fmt.Errorf("engine: register %s: %w", req.AOR, err)
	}

	info := sipstage.Registration{
		ID:          id,
		AOR:         req.AOR,
		Registrar:   res.Registrar,
		ContactUser: contactUser,
		Transport:   res.Transport,
		Expires:     res.Expires,
		ExpiresAt:   res.ExpiresAt,
	}
	entry := &activeReg{
		info:      info,
		aorUser:   aorUser,
		sessionID: s.id,
		handle:    handle,
	}
	if s.ctx.Err() != nil {
		unregCtx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), byeTimeout)
		_ = handle.Unregister(unregCtx)
		cancel()
		return sipstage.Registration{}, sipstage.ErrSessionClosed
	}
	s.engine.registrations.add(entry)
	s.log().InfoContext(s.ctx, "registration active",
		"registration_id", id, "aor", info.AOR, "registrar", info.Registrar,
		"contact_user", info.ContactUser, "expires", info.Expires)
	s.emit(&sipstage.RegistrationActive{
		EventHeader:  sipstage.EventHeader{At: s.now()},
		Registration: info,
	})
	return info, nil
}

// Unregister implements sipstage.Session.
func (s *Session) Unregister(ctx context.Context, id string) error {
	if s.ctx.Err() != nil {
		return sipstage.ErrSessionClosed
	}
	entry, err := s.engine.registrations.remove(id, s.id)
	if err != nil {
		return err
	}
	if err := entry.handle.Unregister(ctx); err != nil {
		return fmt.Errorf("engine: unregister %s: %w", id, err)
	}
	s.log().InfoContext(s.ctx, "registration ended", "registration_id", id, "aor", entry.info.AOR)
	s.emit(&sipstage.RegistrationEnded{
		EventHeader: sipstage.EventHeader{At: s.now()},
		ID:          id,
		AOR:         entry.info.AOR,
		Reason:      sipstage.ReleaseRequested,
	})
	return nil
}

func extractAORUser(aor string) string {
	rest := aor
	if after, ok := strings.CutPrefix(rest, "sip:"); ok {
		rest = after
	} else if after, ok := strings.CutPrefix(rest, "sips:"); ok {
		rest = after
	}
	user, _, _ := strings.Cut(rest, "@")
	return user
}
