package engine

import (
	"crypto/rand"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// NumbersConfig controls number shape and lifetime.
type NumbersConfig struct {
	// Prefix is prepended to every random number. Keep it disjoint from the
	// ranges used for specific numbers.
	Prefix     string
	Digits     int           // random digits after the prefix
	DefaultTTL time.Duration // used when a request has no TTL
	MaxTTL     time.Duration
	MaxActive  int
}

// DefaultNumbersConfig returns production defaults: 9 + 10 random digits, 2 min TTL.
func DefaultNumbersConfig() NumbersConfig {
	return NumbersConfig{Prefix: "9", Digits: 10, DefaultTTL: 2 * time.Minute, MaxTTL: 30 * time.Minute, MaxActive: 10000}
}

// Validate reports configuration errors.
func (c NumbersConfig) Validate() error {
	if !isDigits(c.Prefix) {
		return fmt.Errorf("engine: numbers.prefix %q must be digits", c.Prefix)
	}
	switch {
	case c.Digits < 6 || c.Digits > 15:
		return fmt.Errorf("engine: numbers.digits must be in [6, 15], got %d", c.Digits)
	case c.DefaultTTL <= 0 || c.MaxTTL < c.DefaultTTL:
		return fmt.Errorf("engine: need 0 < numbers.default_ttl <= numbers.max_ttl, got %s / %s", c.DefaultTTL, c.MaxTTL)
	case c.MaxActive <= 0:
		return fmt.Errorf("engine: numbers.max_active must be positive")
	}
	return nil
}

// reservation is a number bound to a session.
type reservation struct {
	sipstage.Reservation
	sessionID string
	calls     int
}

// numberTable routes dialled numbers to sessions. Its fields change together,
// so it uses a mutex.
type numberTable struct {
	cfg  NumbersConfig
	rand func(max *big.Int) (*big.Int, error)

	mu     sync.Mutex
	active map[string]*reservation
}

func newNumberTable(cfg NumbersConfig) *numberTable {
	return &numberTable{
		cfg:    cfg,
		rand:   func(max *big.Int) (*big.Int, error) { return rand.Int(rand.Reader, max) },
		active: make(map[string]*reservation),
	}
}

// reserve binds a number to sessionID. allowed decides whether the caller may
// hold the number. Reservations found expired on the way are removed and
// returned, so their holders can be told.
func (t *numberTable) reserve(sessionID string, req sipstage.ReserveRequest, allowed func(string) bool) (sipstage.Reservation, []reservation, error) {
	if req.TTL < 0 || req.MaxCalls < 0 {
		return sipstage.Reservation{}, nil, fmt.Errorf("engine: ttl and max_calls must not be negative: %w", sipstage.ErrInvalidArgument)
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = t.cfg.DefaultTTL
	}
	ttl = min(ttl, t.cfg.MaxTTL)

	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	expired := t.expireLocked(now)
	r, err := t.reserveLocked(sessionID, req, ttl, now, allowed)
	return r, expired, err
}

func (t *numberTable) reserveLocked(sessionID string, req sipstage.ReserveRequest, ttl time.Duration, now time.Time, allowed func(string) bool) (sipstage.Reservation, error) {
	if len(t.active) >= t.cfg.MaxActive {
		return sipstage.Reservation{}, fmt.Errorf("engine: %d active reservations: %w", len(t.active), sipstage.ErrPoolFull)
	}

	number := req.Number
	if number == "" {
		n, err := t.randomLocked()
		if err != nil {
			return sipstage.Reservation{}, err
		}
		number = n
	} else if !isDialable(number) {
		return sipstage.Reservation{}, fmt.Errorf("engine: number %q: %w", number, sipstage.ErrInvalidArgument)
	}
	if !allowed(number) {
		return sipstage.Reservation{}, fmt.Errorf("engine: number %s: %w", number, sipstage.ErrNumberForbidden)
	}
	if _, taken := t.active[number]; taken {
		return sipstage.Reservation{}, fmt.Errorf("engine: number %s: %w", number, sipstage.ErrNumberInUse)
	}

	r := &reservation{
		Reservation: sipstage.Reservation{
			Number:    number,
			ExpiresAt: now.Add(ttl),
			MaxCalls:  req.MaxCalls,
			Labels:    maps.Clone(req.Labels),
		},
		sessionID: sessionID,
	}
	t.active[number] = r
	return r.Reservation, nil
}

func (t *numberTable) randomLocked() (string, error) {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(t.cfg.Digits)), nil)
	for range 16 {
		n, err := t.rand(limit)
		if err != nil {
			return "", fmt.Errorf("engine: random source: %w", err)
		}
		number := fmt.Sprintf("%s%0*d", t.cfg.Prefix, t.cfg.Digits, n)
		if _, taken := t.active[number]; !taken {
			return number, nil
		}
	}
	return "", fmt.Errorf("engine: no free random number: %w", sipstage.ErrPoolFull)
}

// route accounts one INVITE to number. It returns the owning session, the
// attempt number (1-based) and whether this attempt used up MaxCalls.
func (t *numberTable) route(number string) (sessionID string, attempt int, exhausted, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, found := t.active[number]
	if !found || !time.Now().Before(r.ExpiresAt) {
		return "", 0, false, false
	}
	r.calls++
	exhausted = r.MaxCalls > 0 && r.calls >= r.MaxCalls
	if exhausted {
		delete(t.active, number)
	}
	return r.sessionID, r.calls, exhausted, true
}

// release frees number if sessionID holds it.
func (t *numberTable) release(number, sessionID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.active[number]
	if !ok || r.sessionID != sessionID {
		return fmt.Errorf("engine: number %s: %w", number, sipstage.ErrNotFound)
	}
	delete(t.active, number)
	return nil
}

// releaseSession frees every number held by sessionID and returns them.
func (t *numberTable) releaseSession(sessionID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var released []string
	for n, r := range t.active {
		if r.sessionID == sessionID {
			delete(t.active, n)
			released = append(released, n)
		}
	}
	return released
}

// expire removes reservations past their TTL and returns them.
func (t *numberTable) expire() []reservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.expireLocked(time.Now())
}

func (t *numberTable) expireLocked(now time.Time) []reservation {
	var expired []reservation
	for n, r := range t.active {
		if !now.Before(r.ExpiresAt) {
			delete(t.active, n)
			expired = append(expired, *r)
		}
	}
	return expired
}

// list returns a snapshot of the live reservations.
func (t *numberTable) list() []reservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	out := make([]reservation, 0, len(t.active))
	for _, r := range t.active {
		if now.Before(r.ExpiresAt) {
			out = append(out, *r)
		}
	}
	return out
}

func (t *numberTable) len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active)
}

// matchNumber reports whether number matches pattern: "*" matches all,
// a trailing "*" matches a prefix, anything else must match exactly.
func matchNumber(pattern, number string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(number, prefix)
	}
	return pattern == number
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isDialable accepts SIP URI user parts used as numbers: digits, letters,
// '+', '-', '_' and '.', at most 32 characters.
func isDialable(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r == '+', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}
