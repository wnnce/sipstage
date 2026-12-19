package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// newCall builds the call of an inbound dialog; the session starts it.
func newCall(s *Session, d port.InboundDialog, info sipstage.CallInfo) *Call {
	info.Direction = sipstage.DirectionInbound
	c := newCallBase(s, info, stateIncoming)
	c.dialog, c.in = d, d
	c.acks = make(chan ackResult)
	s.log().InfoContext(c.ctx, "call incoming",
		"attempt", info.Attempt, "from", info.From, "source", info.Source.String(),
		"transport", info.Transport, "sip_call_id", info.SIPCallID, "codecs", info.Codecs)
	return c
}

// Ring implements sipstage.Call.
func (c *Call) Ring(ctx context.Context, headers ...sipstage.Header) error {
	return c.do(ctx, func() error {
		if !c.awaitingAnswer() {
			return c.stateError("ring")
		}
		c.acted = true
		if err := c.in.Respond(180, "Ringing", headers); err != nil {
			return fmt.Errorf("engine: send 180: %w", err)
		}
		c.state.Store(stateRinging)
		c.log().InfoContext(c.ctx, "call ringing")
		return nil
	})
}

// Answer implements sipstage.Call. It returns once the ACK of the 200 OK
// arrived; the call loop stays free meanwhile, so a hangup or a BYE is
// handled while the 200 OK is retransmitted.
func (c *Call) Answer(ctx context.Context, headers ...sipstage.Header) error {
	var done <-chan error
	if err := c.do(ctx, func() error {
		var err error
		done, err = c.answer(headers)
		return err
	}); err != nil {
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ackResult is how our 2xx ended: acknowledged, or not.
type ackResult struct {
	err  error
	done chan<- error // the waiting Answer
}

// Reject implements sipstage.Call.
func (c *Call) Reject(ctx context.Context, code int, reason string, headers ...sipstage.Header) error {
	if code < 300 || code > 699 {
		return fmt.Errorf("engine: reject code %d: %w", code, sipstage.ErrInvalidArgument)
	}
	return c.do(ctx, func() error {
		if !c.awaitingAnswer() {
			return c.stateError("reject")
		}
		c.acted = true
		c.reject(code, reason, headers, errRejected)
		return nil
	})
}

// Ignore implements sipstage.Call.
func (c *Call) Ignore(ctx context.Context) error {
	return c.do(ctx, func() error {
		if !c.awaitingAnswer() {
			return c.stateError("ignore")
		}
		c.acted = true
		c.ignored = true
		c.log().InfoContext(c.ctx, "call ignored")
		return nil
	})
}

// Challenge implements sipstage.Call.
func (c *Call) Challenge(ctx context.Context, req sipstage.ChallengeRequest) error {
	code := cmp.Or(req.Code, 401)
	if code != 401 && code != 407 {
		return fmt.Errorf("engine: challenge code %d (must be 401 or 407): %w", code, sipstage.ErrInvalidArgument)
	}
	realm := cmp.Or(req.Realm, "sipstage")
	nonce := cmp.Or(req.Nonce, rand.Text())
	alg := strings.ToUpper(cmp.Or(req.Algorithm, "MD5"))
	if alg != "MD5" && alg != "SHA-256" {
		return fmt.Errorf("engine: challenge algorithm %q (MD5 or SHA-256): %w", alg, sipstage.ErrInvalidArgument)
	}
	headerName, reason := "WWW-Authenticate", "Unauthorized"
	if code == 407 {
		headerName, reason = "Proxy-Authenticate", "Proxy Authentication Required"
	}
	authVal := fmt.Sprintf(`Digest realm=%q, nonce=%q, algorithm=%s, qop="auth"`, realm, nonce, alg)
	headers := append([]sipstage.Header{{Name: headerName, Value: authVal}}, req.Headers...)
	return c.do(ctx, func() error {
		if !c.awaitingAnswer() {
			return c.stateError("challenge")
		}
		c.acted = true
		c.reject(code, reason, headers, errRejected)
		return nil
	})
}

// awaitingAnswer reports whether this is an inbound call we have not answered.
func (c *Call) awaitingAnswer() bool {
	s := c.state.Load()
	return c.in != nil && (s == stateIncoming || s == stateRinging)
}

// EarlyMedia implements sipstage.Call.
func (c *Call) EarlyMedia(ctx context.Context, headers ...sipstage.Header) error {
	return c.do(ctx, func() error {
		if !c.awaitingAnswer() || c.early.Load() {
			return c.stateError("early media")
		}
		c.acted = true
		if err := c.openMedia(); err != nil {
			return err
		}
		if err := c.in.EarlyMedia(c.localSDP, headers); err != nil {
			return fmt.Errorf("engine: send 183: %w", err)
		}
		c.startEarly()
		return nil
	})
}

// openMedia creates the media of an inbound call and answers the offer,
// for early media or the answer, whichever comes first. If that fails the
// call is rejected. Loop goroutine only.
func (c *Call) openMedia() error {
	if !c.session.mediaCall.CompareAndSwap(nil, c) {
		return fmt.Errorf("engine: open media: %w", sipstage.ErrMediaBusy)
	}
	c.srtp = c.session.engine.cfg.srtpMode(c.info.Transport)
	m, err := c.session.engine.deps.Media.NewMedia(c.ctx, c.mediaOptions())
	if err != nil {
		c.session.mediaCall.Store(nil)
		c.log().ErrorContext(c.ctx, "create media failed", "err", err)
		c.reject(500, "Media Unavailable", nil, fmt.Errorf("engine: create media: %w", err))
		return fmt.Errorf("engine: create media: %w: %w", sipstage.ErrInternal, err)
	}
	sdp, err := m.Answer(c.in.Offer())
	if err != nil {
		m.Close()
		c.session.mediaCall.Store(nil)
		c.log().WarnContext(c.ctx, "sdp offer not acceptable", "srtp", c.srtp, "err", err)
		c.reject(488, "Not Acceptable Here", nil, errRejected)
		return fmt.Errorf("engine: sdp offer: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	c.media, c.localSDP = m, sdp // closed by finish if the call ends unanswered
	return nil
}

// answer starts answering on the loop: media and SDP here (unless early
// media made them), the 200 OK and the wait for its ACK on a goroutine
// that reports to onAck.
func (c *Call) answer(headers []sipstage.Header) (<-chan error, error) {
	if !c.awaitingAnswer() {
		return nil, c.stateError("answer")
	}
	c.acted = true
	if c.media == nil {
		if err := c.openMedia(); err != nil {
			return nil, err
		}
	}
	sdp := c.localSDP
	c.state.Store(stateAnswering)
	done := make(chan error, 1)
	c.sip.Go(func() {
		err := c.in.Answer(sdp, headers)
		select {
		case c.acks <- ackResult{err: err, done: done}:
		case <-c.ctx.Done():
			// Hung up while the 200 OK waited for its ACK: a BYE may only
			// follow the ACK (RFC 3261 15), so it is sent from here.
			if err == nil {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), byeTimeout)
				c.bye(ctx)
				cancel()
			}
			done <- sipstage.ErrCallEnded
		}
	})
	return done, nil
}

// onAck completes answering on the loop.
func (c *Call) onAck(r ackResult) {
	if r.err != nil {
		c.log().WarnContext(c.ctx, "answer failed", "err", r.err)
		c.cancel(fmt.Errorf("engine: answer: %w", r.err))
		r.done <- fmt.Errorf("engine: answer: %w: %w", sipstage.ErrInternal, r.err)
		return
	}
	c.established = true
	c.markAnswered()
	r.done <- nil
}

// reject sends a final non-2xx response and ends the call with cause.
func (c *Call) reject(code int, reason string, headers []sipstage.Header, cause error) {
	c.respondFinal(code, reason, headers)
	c.cancel(cause)
}

// respondFinal sends a final non-2xx response off the loop: sipgo keeps it
// until the ACK, up to 32 s when the ACK is lost.
func (c *Call) respondFinal(code int, reason string, headers []sipstage.Header) {
	c.finalCode, c.finalReason = code, reason
	c.sip.Go(func() {
		if err := c.in.Respond(code, reason, headers); err != nil {
			c.log().WarnContext(c.ctx, "send final response failed", "code", code, "err", err)
			return
		}
		c.log().InfoContext(c.ctx, "call rejected", "code", code, "reason", reason)
	})
}
