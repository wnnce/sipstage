package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// infoQueue bounds DTMF requests waiting to be sent by INFO.
const infoQueue = 16

// SendDTMF implements sipstage.Call.
func (c *Call) SendDTMF(_ context.Context, req sipstage.DTMFRequest) error {
	req, err := req.Normalize()
	if err != nil {
		return fmt.Errorf("engine: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	if req.Method == sipstage.DTMFRFC4733 {
		m, err := c.liveMedia()
		if err != nil {
			return err
		}
		if err := m.SendDTMF(req.Digits, req.Duration, req.Gap); err != nil {
			return fmt.Errorf("engine: %w", err)
		}
		c.log().InfoContext(c.ctx, "dtmf queued", "digits", req.Digits, "method", req.Method)
		return nil
	}

	// INFO needs a confirmed dialog.
	switch c.state.Load() {
	case stateAnswered:
	case stateEnded:
		return sipstage.ErrCallEnded
	default:
		return fmt.Errorf("engine: dtmf by info before the answer: %w", sipstage.ErrInvalidState)
	}
	c.infoOnce.Do(func() {
		c.infos = make(chan sipstage.DTMFRequest, infoQueue)
		c.session.engine.wg.Go(c.sendInfos)
	})
	select {
	case c.infos <- req:
		c.log().InfoContext(c.ctx, "dtmf queued", "digits", req.Digits, "method", req.Method)
		return nil
	default:
		return fmt.Errorf("engine: %d dtmf requests already wait: %w", infoQueue, sipstage.ErrInvalidState)
	}
}

// sendInfos sends queued INFO digits one after the other, each followed
// by its duration and gap, until the call ends. INFO is a transaction that
// may take a while, so it runs here and not on the loop.
func (c *Call) sendInfos() {
	for {
		var req sipstage.DTMFRequest
		select {
		case <-c.ctx.Done():
			return
		case req = <-c.infos:
		}
		for _, digit := range req.Digits {
			at := c.session.now()
			err := c.dialog.SendDTMF(c.ctx, digit, req.Duration)
			if c.ctx.Err() != nil {
				return
			}
			ev := &sipstage.MediaDTMF{
				EventHeader: sipstage.EventHeader{At: at, CallID: c.id},
				Direction:   "tx",
				Digit:       string(digit),
				Duration:    req.Duration,
				Method:      sipstage.DTMFInfo,
			}
			if err != nil {
				ev.Error = err.Error()
				c.log().WarnContext(c.ctx, "dtmf info failed", "digit", string(digit), "err", err)
			}
			c.session.emit(ev)
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(req.Duration + req.Gap):
			}
		}
	}
}

// onDTMF reports a digit received in an INFO. It runs on the SIP stack's
// goroutine and reports from the loop, like every event of the call; a
// digit that arrives as the call ends is dropped.
func (c *Call) onDTMF(digit rune, duration time.Duration) {
	at := c.session.now()
	ctx, cancel := context.WithTimeout(c.ctx, reofferTimeout)
	defer cancel()
	_ = c.do(ctx, func() error {
		c.log().InfoContext(c.ctx, "dtmf received", "digit", string(digit), "method", sipstage.DTMFInfo)
		c.session.emit(&sipstage.MediaDTMF{
			EventHeader: sipstage.EventHeader{At: at, CallID: c.id},
			Direction:   "rx",
			Digit:       string(digit),
			Duration:    duration,
			Method:      sipstage.DTMFInfo,
		})
		return nil
	})
}
