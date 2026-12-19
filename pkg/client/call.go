package client

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const (
	stateDialing int32 = iota
	stateIncoming
	stateRinging
	stateEarly
	stateAnswered
	stateEnded
)

var callStates = [...]sipstage.CallState{
	sipstage.StateDialing, sipstage.StateIncoming, sipstage.StateRinging, sipstage.StateEarly, sipstage.StateAnswered, sipstage.StateEnded,
}

// call is a remote call. Commands go through the session; audio frames are
// written directly via the session's protocol codec.
type call struct {
	s      *session
	info   sipstage.CallInfo
	state  atomic.Int32
	frames chan sipstage.AudioFrame
	done   chan struct{}
	once   sync.Once
}

var _ sipstage.Call = (*call)(nil)

func newCall(s *session, info sipstage.CallInfo) *call {
	return &call{s: s, info: info, frames: make(chan sipstage.AudioFrame, frameBuffer), done: make(chan struct{})}
}

func (c *call) ID() string                        { return c.info.ID }
func (c *call) Info() sipstage.CallInfo           { return c.info }
func (c *call) State() sipstage.CallState         { return callStates[c.state.Load()] }
func (c *call) Audio() <-chan sipstage.AudioFrame { return c.frames }
func (c *call) Done() <-chan struct{}             { return c.done }

func (c *call) hdr() protocol.CommandHeader { return protocol.CommandHeader{CallID: c.info.ID} }

func (c *call) Ring(ctx context.Context, headers ...sipstage.Header) error {
	if err := c.command(ctx, &protocol.RingCallCmd{CommandHeader: c.hdr(), Headers: headers}); err != nil {
		return err
	}
	c.state.CompareAndSwap(stateIncoming, stateRinging)
	return nil
}

// EarlyMedia returns after the platform sent the 183; the call can carry
// audio from then on, even if call.early_media has not been read yet.
func (c *call) EarlyMedia(ctx context.Context, headers ...sipstage.Header) error {
	if err := c.command(ctx, &protocol.EarlyMediaCallCmd{CommandHeader: c.hdr(), Headers: headers}); err != nil {
		return err
	}
	c.s.adoptMediaCall(c.info.ID, stateEarly)
	return nil
}

// Answer returns after the platform confirmed the answer; the call can carry
// audio from then on, even if call.answered has not been read yet.
func (c *call) Answer(ctx context.Context, headers ...sipstage.Header) error {
	if err := c.command(ctx, &protocol.AnswerCallCmd{CommandHeader: c.hdr(), Headers: headers}); err != nil {
		return err
	}
	c.s.adoptMediaCall(c.info.ID, stateAnswered)
	return nil
}

func (c *call) Reject(ctx context.Context, code int, reason string, headers ...sipstage.Header) error {
	return c.command(ctx, &protocol.RejectCallCmd{CommandHeader: c.hdr(), Code: code, Reason: reason, Headers: headers})
}

func (c *call) Ignore(ctx context.Context) error {
	return c.command(ctx, &protocol.IgnoreCallCmd{CommandHeader: c.hdr()})
}

func (c *call) Challenge(ctx context.Context, req sipstage.ChallengeRequest) error {
	return c.command(ctx, &protocol.ChallengeCallCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) Hold(ctx context.Context) error {
	return c.command(ctx, &protocol.HoldCallCmd{CommandHeader: c.hdr()})
}

func (c *call) Unhold(ctx context.Context) error {
	return c.command(ctx, &protocol.UnholdCallCmd{CommandHeader: c.hdr()})
}

func (c *call) Refer(ctx context.Context, req sipstage.ReferRequest) error {
	return c.command(ctx, &protocol.ReferCallCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) Request(ctx context.Context, req sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	if c.state.Load() == stateEnded {
		return sipstage.SIPResponse{}, sipstage.ErrCallEnded
	}
	ack, err := c.s.do(ctx, &protocol.RequestCallCmd{CommandHeader: c.hdr(), Request: req})
	if err != nil {
		return sipstage.SIPResponse{}, err
	}
	var resp sipstage.SIPResponse
	if err := ack.DecodeResult(&resp); err != nil {
		return sipstage.SIPResponse{}, fmt.Errorf("client: decode sip response: %w", err)
	}
	return resp, nil
}

func (c *call) Respond(ctx context.Context, req sipstage.SIPRespondRequest) error {
	return c.command(ctx, &protocol.RespondCallCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) Hangup(ctx context.Context, headers ...sipstage.Header) error {
	return c.command(ctx, &protocol.HangupCallCmd{CommandHeader: c.hdr(), Headers: headers})
}

// SendAudio writes one uplink frame. The platform routes it to the session's
// answered call, so only that call may send.
func (c *call) SendAudio(_ context.Context, frame sipstage.AudioFrame) error {
	if err := frame.Format.ValidateUplink(); err != nil {
		return fmt.Errorf("client: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	if s := c.state.Load(); c.s.mediaCall.Load() != c || (s != stateAnswered && s != stateEarly) {
		return fmt.Errorf("client: call %s has no media: %w", c.info.ID, sipstage.ErrInvalidState)
	}
	return c.s.codec.WriteAudio(c.s, frame)
}

func (c *call) Mark(ctx context.Context, name string) error {
	return c.command(ctx, &protocol.MarkMediaCmd{CommandHeader: c.hdr(), Name: name})
}

func (c *call) ClearAudio(ctx context.Context) error {
	return c.command(ctx, &protocol.ClearMediaCmd{CommandHeader: c.hdr()})
}

func (c *call) Play(ctx context.Context, req sipstage.PlayRequest) error {
	return c.command(ctx, &protocol.PlayMediaCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) DetectSpeech(ctx context.Context, cfg *audio.SpeechConfig) error {
	return c.command(ctx, &protocol.DetectSpeechCmd{CommandHeader: c.hdr(), Config: cfg})
}

func (c *call) StartRecording(ctx context.Context, req sipstage.RecordRequest) error {
	return c.command(ctx, &protocol.StartRecordingCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) StopRecording(ctx context.Context) error {
	return c.command(ctx, &protocol.StopRecordingCmd{CommandHeader: c.hdr()})
}

func (c *call) SendDTMF(ctx context.Context, req sipstage.DTMFRequest) error {
	return c.command(ctx, &protocol.SendDTMFCmd{CommandHeader: c.hdr(), Request: req})
}

func (c *call) command(ctx context.Context, cmd protocol.Command) error {
	if c.state.Load() == stateEnded {
		return sipstage.ErrCallEnded
	}
	_, err := c.s.do(ctx, cmd)
	return err
}

// deliver queues a downlink frame, dropping the oldest when full. Only the
// connection's read loop calls it.
func (c *call) deliver(f sipstage.AudioFrame) {
	select {
	case c.frames <- f:
		return
	default:
	}
	select {
	case old := <-c.frames:
		old.Release()
	default:
	}
	select {
	case c.frames <- f:
	default:
		f.Release()
	}
}

// end marks the call ended and closes its channels once.
func (c *call) end() {
	c.once.Do(func() {
		c.state.Store(stateEnded)
		c.s.mediaCall.CompareAndSwap(c, nil)
		close(c.done)
		close(c.frames)
	})
}
