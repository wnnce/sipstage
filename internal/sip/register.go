package sip

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const (
	defaultRegisterExpires = 60 * time.Second
	unregisterTimeout      = 5 * time.Second
	minRegisterRetry       = time.Second
	maxRegisterRetry       = 30 * time.Second
)

type registerRoute struct {
	aor       sip.Uri
	registrar sip.Uri
	route     *sip.Uri
	transport string
	nextHost  string
}

func parseRegisterRoute(req sipstage.RegisterRequest) (registerRoute, error) {
	if req.Expires < 0 {
		return registerRoute{}, fmt.Errorf("sip: register expires must not be negative: %w", sipstage.ErrInvalidArgument)
	}
	aor, aorTransport, err := parseTarget(req.AOR)
	if err != nil {
		return registerRoute{}, err
	}
	var regURI sip.Uri
	regTransport := aorTransport
	if req.Registrar != "" {
		regURI, regTransport, err = parseSIPURI("registrar", req.Registrar)
		if err != nil {
			return registerRoute{}, err
		}
		regURI.User = ""
	} else {
		regURI = *aor.Clone()
		regURI.User = ""
	}
	out := registerRoute{
		aor:       aor,
		registrar: regURI,
		transport: regTransport,
		nextHost:  regURI.Host,
	}
	if req.Proxy != "" {
		proxy, proxyTransport, err := parseProxy(req.Proxy)
		if err != nil {
			return registerRoute{}, err
		}
		out.route = &proxy
		out.transport = proxyTransport
		out.nextHost = proxy.Host
	}
	return out, nil
}

// RegisterTarget implements port.Registrar.
func (s *Server) RegisterTarget(req sipstage.RegisterRequest) (port.DialTarget, error) {
	rr, err := parseRegisterRoute(req)
	if err != nil {
		return port.DialTarget{}, err
	}
	return port.DialTarget{Host: rr.nextHost, Transport: rr.transport}, nil
}

// Register implements port.Registrar.
func (s *Server) Register(regCtx, callCtx context.Context, opts port.RegistrationOptions) (port.Registration, port.RegistrationResult, error) {
	rr, err := parseRegisterRoute(opts.Request)
	if err != nil {
		return nil, port.RegistrationResult{}, err
	}
	t := s.transport(rr.transport)
	if t == nil {
		return nil, port.RegistrationResult{}, fmt.Errorf("sip: %s is not enabled: %w", rr.transport, sipstage.ErrInvalidArgument)
	}

	expires := cmp.Or(opts.Request.Expires, defaultRegisterExpires)
	if expires < time.Second {
		return nil, port.RegistrationResult{}, fmt.Errorf("sip: register expires must be at least 1s: %w", sipstage.ErrInvalidArgument)
	}
	contact := *t.contact.Address.Clone()
	contact.User = opts.ContactUser

	ctx, cancel := context.WithCancelCause(regCtx)
	r := &sipRegistration{
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		srv:         s,
		t:           t,
		id:          opts.ID,
		aor:         rr.aor,
		registrar:   rr.registrar,
		route:       rr.route,
		contact:     sip.ContactHeader{Address: contact},
		username:    cmp.Or(opts.Request.Username, rr.aor.User),
		password:    opts.Request.Password,
		headers:     opts.Request.Headers,
		callID:      rand.Text(),
		reqExpires:  expires,
		onActive:    opts.OnActive,
		onFailed:    opts.OnFailed,
		unregReason: errors.New("unregistered"),
	}

	granted, err := r.registerOnce(callCtx, r.reqExpires)
	if err != nil {
		cancel(err)
		close(r.done)
		return nil, port.RegistrationResult{}, err
	}
	now := time.Now()
	res := port.RegistrationResult{
		Registrar: rr.registrar.String(),
		Transport: t.name,
		Expires:   granted,
		ExpiresAt: now.Add(granted),
	}
	go r.run(granted)
	return r, res, nil
}

type sipRegistration struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}

	srv         *Server
	t           *transport
	id          string
	aor         sip.Uri
	registrar   sip.Uri
	route       *sip.Uri
	contact     sip.ContactHeader
	username    string
	password    string
	headers     []sipstage.Header
	callID      string
	reqExpires  time.Duration
	onActive    func(expires time.Duration, expiresAt time.Time)
	onFailed    func(code int, reason, errMsg string)
	unregReason error

	mu   sync.Mutex
	cseq uint32
}

func (r *sipRegistration) nextCSeq() uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cseq++
	return r.cseq
}

func (r *sipRegistration) syncCSeq(req *sip.Request) {
	if h := req.CSeq(); h != nil {
		r.mu.Lock()
		if h.SeqNo > r.cseq {
			r.cseq = h.SeqNo
		}
		r.mu.Unlock()
	}
}

func (r *sipRegistration) buildRequest(expiresSeconds uint32) *sip.Request {
	req := sip.NewRequest(sip.REGISTER, *r.registrar.Clone())
	req.SetTransport(strings.ToUpper(r.t.name))
	if r.route != nil {
		req.AppendHeader(&sip.RouteHeader{Address: *r.route.Clone()})
	}
	callID := sip.CallIDHeader(r.callID)
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: r.nextCSeq(), MethodName: sip.REGISTER})

	from := &sip.FromHeader{Address: *r.aor.Clone(), Params: sip.NewParams()}
	from.Params.Add("tag", sip.GenerateTagN(16))
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: *r.aor.Clone()})
	req.AppendHeader(sip.HeaderClone(&r.contact))

	exp := sip.ExpiresHeader(expiresSeconds)
	req.AppendHeader(&exp)
	for _, h := range toHeaders(r.headers) {
		req.AppendHeader(h)
	}
	return req
}

func (r *sipRegistration) sendWithAuth(ctx context.Context, expiresSeconds uint32) (*sip.Response, error) {
	req := r.buildRequest(expiresSeconds)
	res, err := r.t.client.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("sip: register: %w", err)
	}
	if (res.StatusCode == sip.StatusUnauthorized || res.StatusCode == sip.StatusProxyAuthRequired) && r.password != "" {
		res, err = r.t.client.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{
			Username: r.username,
			Password: r.password,
		})
		r.syncCSeq(req)
		if err != nil {
			return nil, fmt.Errorf("sip: register auth: %w", err)
		}
	}
	return res, nil
}

func (r *sipRegistration) registerOnce(ctx context.Context, requested time.Duration) (time.Duration, error) {
	secs := durationSeconds(requested)
	res, err := r.sendWithAuth(ctx, secs)
	if err != nil {
		return 0, err
	}
	// RFC 3261 §10.2.8: honor 423 Interval Too Brief once using Min-Expires.
	if res.StatusCode == 423 {
		if minSec := parseHeaderSeconds(res.GetHeader("Min-Expires")); minSec > secs {
			secs = minSec
			r.reqExpires = time.Duration(minSec) * time.Second
			res, err = r.sendWithAuth(ctx, secs)
			if err != nil {
				return 0, err
			}
		}
	}
	if !res.IsSuccess() {
		return 0, &port.RejectedError{Code: res.StatusCode, Reason: res.Reason}
	}
	granted := grantedExpires(res, secs)
	return time.Duration(granted) * time.Second, nil
}

func (r *sipRegistration) run(current time.Duration) {
	defer close(r.done)

	delay := refreshDelay(current)
	backoff := time.Duration(0)
	timer := time.NewTimer(delay)
	defer timer.Stop()

	for {
		select {
		case <-r.ctx.Done():
			unregCtx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), unregisterTimeout)
			_, err := r.sendWithAuth(unregCtx, 0)
			cancel()
			if err != nil {
				r.srv.log.DebugContext(r.ctx, "unregister failed", "registration_id", r.id, "err", err)
			}
			return
		case <-timer.C:
			attemptTimeout := min(max(current/2, 5*time.Second), 15*time.Second)
			attemptCtx, cancel := context.WithTimeout(r.ctx, attemptTimeout)
			granted, err := r.registerOnce(attemptCtx, r.reqExpires)
			cancel()
			if err != nil {
				if r.ctx.Err() != nil {
					continue
				}
				var rej *port.RejectedError
				if errors.As(err, &rej) {
					if r.onFailed != nil {
						r.onFailed(rej.Code, rej.Reason, err.Error())
					}
				} else if r.onFailed != nil {
					r.onFailed(0, "", err.Error())
				}
				if backoff == 0 {
					backoff = minRegisterRetry
				} else {
					backoff = min(backoff*2, maxRegisterRetry)
				}
				timer.Reset(backoff)
				continue
			}
			backoff = 0
			current = granted
			if r.onActive != nil {
				r.onActive(granted, time.Now().Add(granted))
			}
			timer.Reset(refreshDelay(current))
		}
	}
}

func (r *sipRegistration) Unregister(ctx context.Context) error {
	r.cancel(r.unregReason)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *sipRegistration) Done() <-chan struct{} { return r.done }

// refreshDelay schedules renewal before expiry: at 4/5 of the lifetime (or
// 30 s before expiry for long lifetimes), and half for very short ones.
func refreshDelay(expires time.Duration) time.Duration {
	if expires <= 10*time.Second {
		return max(expires/2, 500*time.Millisecond)
	}
	return max(expires*4/5, expires-30*time.Second)
}

func grantedExpires(res *sip.Response, fallback uint32) uint32 {
	if c := res.Contact(); c != nil && c.Params != nil {
		if v, ok := c.Params.Get("expires"); ok {
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32); err == nil && n > 0 {
				return uint32(n)
			}
		}
	}
	if n := parseHeaderSeconds(res.GetHeader("Expires")); n > 0 {
		return n
	}
	return fallback
}

func durationSeconds(d time.Duration) uint32 {
	if d <= time.Second {
		return 1
	}
	s := d / time.Second
	if s > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(s)
}

func parseHeaderSeconds(h sip.Header) uint32 {
	if h == nil {
		return 0
	}
	n, err := strconv.ParseUint(strings.TrimSpace(h.Value()), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}
