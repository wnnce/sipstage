package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// defaultRingTimeout bounds an outbound call that is never answered.
const defaultRingTimeout = 60 * time.Second

// answerResult is the outcome of an outbound INVITE.
type answerResult struct {
	sdp []byte
	err error
}

// Dial implements sipstage.Session. The INVITE is answered on a separate
// goroutine (waitAnswer) whose result the call loop handles in onAnswer.
func (s *Session) Dial(ctx context.Context, req sipstage.DialRequest) (sipstage.Call, error) {
	if s.ctx.Err() != nil {
		return nil, sipstage.ErrSessionClosed
	}
	dialer := s.engine.deps.Dialer
	if dialer == nil {
		return nil, fmt.Errorf("engine: dialing is not configured: %w", sipstage.ErrInvalidArgument)
	}
	target, err := dialer.Target(req.Target, req.Proxy)
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	if !s.principal.mayDial(target.Host) {
		s.log().WarnContext(s.ctx, "dial target not allowed", "target", req.Target)
		return nil, fmt.Errorf("engine: dial %s: %w", target.Host, sipstage.ErrDialForbidden)
	}
	if !req.SRTP.Valid() {
		return nil, fmt.Errorf("engine: srtp %q must be off, optional or required: %w", req.SRTP, sipstage.ErrInvalidArgument)
	}
	if req.Timeout < 0 {
		return nil, fmt.Errorf("engine: dial timeout must not be negative: %w", sipstage.ErrInvalidArgument)
	}
	if req.Timeout == 0 {
		req.Timeout = defaultRingTimeout
	}

	c := newCallBase(s, sipstage.CallInfo{Direction: sipstage.DirectionOutbound}, stateDialing)
	c.answers = make(chan answerResult, 1)
	c.ringTimeout = req.Timeout
	c.srtp = cmp.Or(req.SRTP, s.engine.cfg.srtpMode(target.Transport))
	// Registered before the INVITE goes out, under the lock that session
	// teardown takes, so a closing session always waits for this call.
	if err := s.addCall(c); err != nil {
		c.cancel(err)
		return nil, err
	}
	if !s.mediaCall.CompareAndSwap(nil, c) {
		s.abandon(c, sipstage.ErrMediaBusy)
		return nil, fmt.Errorf("engine: dial: %w", sipstage.ErrMediaBusy)
	}
	if err := c.dial(ctx, dialer, req); err != nil {
		s.mediaCall.CompareAndSwap(c, nil)
		s.abandon(c, err)
		s.log().WarnContext(s.ctx, "dial failed", "target", req.Target, "err", err)
		return nil, err
	}

	s.log().InfoContext(c.ctx, "call dialing", "target", req.Target, "from", c.info.From,
		"sip_call_id", c.info.SIPCallID, "timeout", req.Timeout, "srtp", c.srtp)
	c.start(&sipstage.CallDialing{EventHeader: sipstage.EventHeader{At: s.now(), CallID: c.id}, CallInfo: c.info})
	s.engine.wg.Go(c.waitAnswer)
	return c, nil
}

// dial opens media and sends the INVITE with its offer.
func (c *Call) dial(ctx context.Context, dialer port.Dialer, req sipstage.DialRequest) error {
	m, err := c.session.engine.deps.Media.NewMedia(c.ctx, c.mediaOptions())
	if err != nil {
		return fmt.Errorf("engine: create media: %w: %w", sipstage.ErrInternal, err)
	}
	offer, err := m.Offer()
	if err != nil {
		m.Close()
		return fmt.Errorf("engine: sdp offer: %w: %w", sipstage.ErrInternal, err)
	}
	out, err := dialer.Dial(ctx, req, offer)
	if err != nil {
		m.Close()
		return fmt.Errorf("engine: dial %s: %w", req.Target, err)
	}
	info := out.Info()
	info.ID, info.Direction = c.id, sipstage.DirectionOutbound
	c.info, c.media, c.out, c.dialog = info, m, out, out
	return nil
}

// waitAnswer waits for the final response. Cancelling the call's ctx makes
// the dialog send CANCEL.
func (c *Call) waitAnswer() {
	sdp, err := c.out.WaitAnswer(c.ctx, c.onProgress)
	if err == nil && c.ctx.Err() != nil {
		// Answered after the call was given up: close the dialog properly.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), byeTimeout)
		defer cancel()
		c.log().InfoContext(ctx, "answer arrived after the call ended, hanging up")
		_ = c.out.Ack(ctx)
		_ = c.out.Bye(ctx, nil)
		return
	}
	c.answers <- answerResult{sdp: sdp, err: err}
}

// onProgress reports a provisional response and starts early media with
// the first SDP one. It runs on the INVITE waiter's goroutine.
func (c *Call) onProgress(code int, reason string, sdp []byte) {
	if code >= 180 {
		c.state.CompareAndSwap(stateDialing, stateRinging)
	}
	c.log().InfoContext(c.ctx, "call progress", "code", code, "reason", reason, "sdp", len(sdp) > 0)
	c.session.emit(&sipstage.CallProgress{
		EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
		Code:        code,
		Reason:      reason,
	})
	if len(sdp) == 0 || c.early.Load() {
		return
	}
	_ = c.do(c.ctx, func() error { // fails only once the call has ended
		if err := c.media.Accept(sdp); err != nil {
			c.log().WarnContext(c.ctx, "early media sdp not acceptable, ignored", "code", code, "err", err)
			return nil
		}
		c.startEarly()
		return nil
	})
}

// onAnswer handles the INVITE outcome on the loop goroutine and reports
// whether the call is now answered.
func (c *Call) onAnswer(r answerResult) bool {
	if r.err != nil {
		var rejected *port.RejectedError
		if errors.As(r.err, &rejected) {
			c.finalCode, c.finalReason = rejected.Code, rejected.Reason
			c.log().InfoContext(c.ctx, "call rejected by remote", "code", rejected.Code, "reason", rejected.Reason)
			c.cancel(fmt.Errorf("%w: %w", errRejected, r.err))
		} else {
			c.log().WarnContext(c.ctx, "outbound call failed", "err", r.err)
			c.cancel(fmt.Errorf("engine: invite: %w", r.err))
		}
		return false
	}
	if err := c.out.Ack(c.ctx); err != nil {
		c.log().WarnContext(c.ctx, "send ACK failed", "err", err)
	}
	c.established = true // finish ends it with BYE whatever happens next
	if err := c.media.Accept(r.sdp); err != nil {
		c.log().WarnContext(c.ctx, "sdp answer not acceptable", "err", err)
		c.cancel(fmt.Errorf("engine: sdp answer: %w", err))
		return false
	}
	c.markAnswered()
	return true
}

// dropLateAnswer hangs up a 2xx that the loop did not get to handle.
func (c *Call) dropLateAnswer(ctx context.Context) {
	select {
	case r := <-c.answers:
		if r.err == nil {
			c.log().InfoContext(ctx, "answer arrived as the call ended, hanging up")
			_ = c.out.Ack(ctx)
			_ = c.out.Bye(ctx, nil)
		}
	default:
	}
}
