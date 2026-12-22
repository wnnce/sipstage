package ws

import (
	"fmt"

	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// execute runs one typed command and returns the ack result.
func (c *conn) execute(cmd protocol.Command) (any, error) {
	switch m := cmd.(type) {
	case *protocol.OpenSessionCmd:
		return c.open(m)
	case *protocol.ResumeSessionCmd:
		return c.resume(m)
	}

	s := c.current()
	if s == nil {
		return nil, fmt.Errorf("ws: %s before session.open: %w", cmd.CommandName(), sipstage.ErrInvalidState)
	}
	switch m := cmd.(type) {
	case *protocol.CloseSessionCmd:
		return nil, nil // closed by the command loop after the ack
	case *protocol.ReserveNumberCmd:
		return s.Reserve(c.ctx, m.Request)
	case *protocol.ReleaseNumberCmd:
		return nil, s.Release(c.ctx, m.Number)
	case *protocol.RegisterCmd:
		return s.Register(c.ctx, m.Request)
	case *protocol.UnregisterCmd:
		return nil, s.Unregister(c.ctx, m.ID)
	case *protocol.DialCallCmd:
		call, err := s.Dial(c.ctx, m.Request)
		if err != nil {
			return nil, err
		}
		return call.Info(), nil
	}

	call, err := c.call(s, cmd.CommandCallID())
	if err != nil {
		return nil, err
	}
	return callCommand(c, call, cmd)
}

func callCommand(c *conn, call sipstage.Call, cmd protocol.Command) (any, error) {
	switch m := cmd.(type) {
	case *protocol.RingCallCmd:
		return nil, call.Ring(c.ctx, m.Headers...)
	case *protocol.EarlyMediaCallCmd:
		return nil, call.EarlyMedia(c.ctx, m.Headers...)
	case *protocol.AnswerCallCmd:
		return nil, call.Answer(c.ctx, m.Headers...)
	case *protocol.RejectCallCmd:
		return nil, call.Reject(c.ctx, m.Code, m.Reason, m.Headers...)
	case *protocol.IgnoreCallCmd:
		return nil, call.Ignore(c.ctx)
	case *protocol.ChallengeCallCmd:
		return nil, call.Challenge(c.ctx, m.Request)
	case *protocol.HoldCallCmd:
		return nil, call.Hold(c.ctx)
	case *protocol.UnholdCallCmd:
		return nil, call.Unhold(c.ctx)
	case *protocol.ReferCallCmd:
		return nil, call.Refer(c.ctx, m.Request)
	case *protocol.RequestCallCmd:
		return call.Request(c.ctx, m.Request)
	case *protocol.RespondCallCmd:
		return nil, call.Respond(c.ctx, m.Request)
	case *protocol.HangupCallCmd:
		return nil, call.Hangup(c.ctx, m.Headers...)
	case *protocol.MarkMediaCmd:
		return nil, call.Mark(c.ctx, m.Name)
	case *protocol.ClearMediaCmd:
		return nil, call.ClearAudio(c.ctx)
	case *protocol.PlayMediaCmd:
		return nil, call.Play(c.ctx, m.Request)
	case *protocol.DetectSpeechCmd:
		return nil, call.DetectSpeech(c.ctx, m.Config)
	case *protocol.StartRecordingCmd:
		return nil, call.StartRecording(c.ctx, m.Request)
	case *protocol.StopRecordingCmd:
		return nil, call.StopRecording(c.ctx)
	case *protocol.SendDTMFCmd:
		return nil, call.SendDTMF(c.ctx, m.Request)
	default:
		return nil, fmt.Errorf("%w %q: %w", protocol.ErrUnknownCommand, cmd.CommandName(), sipstage.ErrInvalidArgument)
	}
}

func (c *conn) open(cmd *protocol.OpenSessionCmd) (any, error) {
	if c.current() != nil {
		return nil, fmt.Errorf("ws: connection already has a session: %w", sipstage.ErrInvalidState)
	}
	s, err := c.h.platform.Open(c.ctx, c.principal, cmd.Options)
	if err != nil {
		return nil, err
	}
	c.attach(s, 0)
	return protocol.SessionInfo{SessionID: s.ID(), Options: s.Options()}, nil
}

func (c *conn) resume(cmd *protocol.ResumeSessionCmd) (any, error) {
	if c.current() != nil {
		return nil, fmt.Errorf("ws: connection already has a session: %w", sipstage.ErrInvalidState)
	}
	s, ok := c.h.platform.Session(cmd.SessionID)
	if !ok || s.Owner() != c.principal.Name {
		return nil, fmt.Errorf("ws: session %s: %w", cmd.SessionID, sipstage.ErrNotFound)
	}
	c.attach(s, cmd.AfterSeq)
	c.h.log.InfoContext(c.ctx, "session resumed", "after_seq", cmd.AfterSeq)
	info := protocol.SessionInfo{SessionID: s.ID(), Options: s.Options()}
	if call, ok := s.MediaCall(); ok {
		info.MediaCallID = call.ID()
	}
	return info, nil
}

// call resolves the target of a call command: the given call, or the call
// that currently has media.
func (c *conn) call(s Session, id string) (sipstage.Call, error) {
	if id == "" {
		if call, ok := s.MediaCall(); ok {
			return call, nil
		}
		return nil, fmt.Errorf("ws: call_id is required when no call has media: %w", sipstage.ErrInvalidArgument)
	}
	call, ok := s.Call(id)
	if !ok {
		return nil, fmt.Errorf("ws: call %s: %w", id, sipstage.ErrNotFound)
	}
	return call, nil
}
