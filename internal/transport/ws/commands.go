package ws

import (
	"fmt"

	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// execute runs one command and returns the ack result.
func (c *conn) execute(cmd protocol.Command) (any, error) {
	switch cmd.Type {
	case protocol.CmdSessionOpen:
		return c.open(cmd)
	case protocol.CmdSessionResume:
		return c.resume(cmd)
	}

	s := c.current()
	if s == nil {
		return nil, fmt.Errorf("ws: %s before session.open: %w", cmd.Type, sipstage.ErrInvalidState)
	}
	switch cmd.Type {
	case protocol.CmdSessionClose:
		return nil, nil // closed by the command loop after the ack
	case protocol.CmdNumberReserve:
		var req sipstage.ReserveRequest
		if err := protocol.DecodeParams(cmd, &req); err != nil {
			return nil, err
		}
		return s.Reserve(c.ctx, req)
	case protocol.CmdNumberRelease:
		var req protocol.NumberRelease
		if err := protocol.DecodeParams(cmd, &req); err != nil {
			return nil, err
		}
		return nil, s.Release(c.ctx, req.Number)
	case protocol.CmdCallDial:
		var req sipstage.DialRequest
		if err := protocol.DecodeParams(cmd, &req); err != nil {
			return nil, err
		}
		call, err := s.Dial(c.ctx, req)
		if err != nil {
			return nil, err
		}
		return call.Info(), nil
	}

	call, err := c.call(s, cmd.CallID)
	if err != nil {
		return nil, err
	}
	return nil, callCommand(c, call, cmd)
}

func callCommand(c *conn, call sipstage.Call, cmd protocol.Command) error {
	switch cmd.Type {
	case protocol.CmdCallRing, protocol.CmdCallEarly, protocol.CmdCallAnswer, protocol.CmdCallHangup:
		var p protocol.CallResponse
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		switch cmd.Type {
		case protocol.CmdCallRing:
			return call.Ring(c.ctx, p.Headers...)
		case protocol.CmdCallEarly:
			return call.EarlyMedia(c.ctx, p.Headers...)
		case protocol.CmdCallAnswer:
			return call.Answer(c.ctx, p.Headers...)
		default:
			return call.Hangup(c.ctx, p.Headers...)
		}
	case protocol.CmdCallReject:
		var p protocol.CallReject
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.Reject(c.ctx, p.Code, p.Reason, p.Headers...)
	case protocol.CmdMediaMark:
		var p protocol.MediaMark
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.Mark(c.ctx, p.Name)
	case protocol.CmdMediaClear:
		return call.ClearAudio(c.ctx)
	case protocol.CmdMediaPlay:
		var p sipstage.PlayRequest
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.Play(c.ctx, p)
	case protocol.CmdSpeechDetect:
		var p protocol.SpeechDetect
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.DetectSpeech(c.ctx, p.Config)
	case protocol.CmdRecordStart:
		var p sipstage.RecordRequest
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.StartRecording(c.ctx, p)
	case protocol.CmdRecordStop:
		return call.StopRecording(c.ctx)
	case protocol.CmdMediaDTMF:
		var p sipstage.DTMFRequest
		if err := protocol.DecodeParams(cmd, &p); err != nil {
			return err
		}
		return call.SendDTMF(c.ctx, p)
	}
	return fmt.Errorf("%w %q: %w", protocol.ErrUnknownCommand, cmd.Type, sipstage.ErrInvalidArgument)
}

func (c *conn) open(cmd protocol.Command) (any, error) {
	if c.current() != nil {
		return nil, fmt.Errorf("ws: connection already has a session: %w", sipstage.ErrInvalidState)
	}
	var opts sipstage.SessionOptions
	if err := protocol.DecodeParams(cmd, &opts); err != nil {
		return nil, err
	}
	s, err := c.h.platform.Open(c.ctx, c.principal, opts)
	if err != nil {
		return nil, err
	}
	c.attach(s, 0)
	return protocol.SessionInfo{SessionID: s.ID(), Options: s.Options()}, nil
}

func (c *conn) resume(cmd protocol.Command) (any, error) {
	if c.current() != nil {
		return nil, fmt.Errorf("ws: connection already has a session: %w", sipstage.ErrInvalidState)
	}
	var p protocol.SessionResume
	if err := protocol.DecodeParams(cmd, &p); err != nil {
		return nil, err
	}
	s, ok := c.h.platform.Session(p.SessionID)
	if !ok || s.Owner() != c.principal.Name {
		return nil, fmt.Errorf("ws: session %s: %w", p.SessionID, sipstage.ErrNotFound)
	}
	c.attach(s, p.AfterSeq)
	c.h.log.InfoContext(c.ctx, "session resumed", "after_seq", p.AfterSeq)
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
