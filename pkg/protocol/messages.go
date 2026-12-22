package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Wire errors.
var (
	ErrShortFrame     = errors.New("protocol: frame shorter than its header")
	ErrBadMagic       = errors.New("protocol: bad magic")
	ErrBadEncoding    = errors.New("protocol: unexpected frame encoding")
	ErrSizeMismatch   = errors.New("protocol: payload size mismatch")
	ErrShortAudio     = errors.New("protocol: audio payload shorter than its header")
	ErrUnknownFormat  = errors.New("protocol: unknown audio format")
	ErrUnknownCommand = errors.New("protocol: unknown command")
	ErrUnexpectedOp   = errors.New("protocol: unexpected websocket opcode")
)

// Command names shared by JSON-based codecs.
const (
	CmdSessionOpen            = "session.open"
	CmdSessionResume          = "session.resume"
	CmdSessionClose           = "session.close"
	CmdNumberReserve          = "number.reserve"
	CmdNumberRelease          = "number.release"
	CmdRegistrationRegister   = "registration.register"
	CmdRegistrationUnregister = "registration.unregister"
	CmdCallDial               = "call.dial"
	CmdCallRing               = "call.ring"
	CmdCallEarly              = "call.early_media"
	CmdCallAnswer             = "call.answer"
	CmdCallReject             = "call.reject"
	CmdCallIgnore             = "call.ignore"
	CmdCallChallenge          = "call.challenge"
	CmdCallHold               = "call.hold"
	CmdCallUnhold             = "call.unhold"
	CmdCallRefer              = "call.refer"
	CmdCallRequest            = "call.request"
	CmdCallRespond            = "call.respond"
	CmdCallHangup             = "call.hangup"
	CmdMediaMark              = "media.mark"
	CmdMediaClear             = "media.clear"
	CmdMediaPlay              = "media.play"
	CmdSpeechDetect           = "media.speech_detect"
	CmdRecordStart            = "media.record_start"
	CmdRecordStop             = "media.record_stop"
	CmdMediaDTMF              = "media.dtmf"
)

// Special message types.
const (
	KindAck   = "ack"
	KindError = "error"
	KindAudio = "media.audio"
)

// ClientMessage is a decoded message sent from consumer to platform.
type ClientMessage interface {
	clientMessage()
}

// ServerMessage is a decoded message sent from platform to consumer.
type ServerMessage interface {
	serverMessage()
}

// AudioMessage carries one audio frame in either direction.
type AudioMessage struct {
	Frame sipstage.AudioFrame
}

func (AudioMessage) clientMessage() {}
func (AudioMessage) serverMessage() {}

// EventMessage carries one platform event.
type EventMessage struct {
	Event sipstage.Event
}

func (EventMessage) serverMessage() {}

// AckMessage acknowledges a successful command and lets the caller decode
// its optional result payload without knowing the wire format.
type AckMessage struct {
	ID     string
	decode func(dst any) error
}

func (AckMessage) serverMessage() {}

// DecodeResult decodes the ack's optional result into dst.
func (a AckMessage) DecodeResult(dst any) error {
	if a.decode == nil {
		return nil
	}
	return a.decode(dst)
}

// ErrorMessage reports a failed command (ID set) or a protocol error.
type ErrorMessage struct {
	ID      string `json:"id,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (ErrorMessage) serverMessage() {}

// Err converts the wire error to a sipstage.Error so errors.Is works.
func (e ErrorMessage) Err() error { return &sipstage.Error{Code: e.Code, Message: e.Message} }

// Command is a decoded control command sent from consumer to platform.
type Command interface {
	ClientMessage
	CommandID() string
	CommandCallID() string
	CommandName() string
	SetCommandID(id string)
}

// CommandHeader carries fields common to every command.
type CommandHeader struct {
	ID     string
	CallID string
}

// CommandID returns the command correlation ID.
func (h *CommandHeader) CommandID() string { return h.ID }

// CommandCallID returns the target call ID, if any.
func (h *CommandHeader) CommandCallID() string { return h.CallID }

// SetCommandID assigns the command correlation ID.
func (h *CommandHeader) SetCommandID(id string) { h.ID = id }

func (*CommandHeader) clientMessage() {}

// Typed commands exchanged between consumer and platform.
type (
	// OpenSessionCmd opens a new session.
	OpenSessionCmd struct {
		CommandHeader
		Options sipstage.SessionOptions
	}
	// ResumeSessionCmd reattaches to a detached session.
	ResumeSessionCmd struct {
		CommandHeader
		SessionID string
		AfterSeq  uint64
	}
	// CloseSessionCmd ends the session.
	CloseSessionCmd struct {
		CommandHeader
	}
	// ReserveNumberCmd reserves a number for the session.
	ReserveNumberCmd struct {
		CommandHeader
		Request sipstage.ReserveRequest
	}
	// ReleaseNumberCmd releases a reserved number.
	ReleaseNumberCmd struct {
		CommandHeader
		Number string
	}
	// RegisterCmd registers a SIP AOR with an external registrar.
	RegisterCmd struct {
		CommandHeader
		Request sipstage.RegisterRequest
	}
	// UnregisterCmd removes an active SIP registration.
	UnregisterCmd struct {
		CommandHeader
		ID string
	}
	// DialCallCmd places an outbound call.
	DialCallCmd struct {
		CommandHeader
		Request sipstage.DialRequest
	}
	// RingCallCmd sends 180 Ringing on an inbound call.
	RingCallCmd struct {
		CommandHeader
		Headers []sipstage.Header
	}
	// EarlyMediaCallCmd sends 183 Session Progress with SDP.
	EarlyMediaCallCmd struct {
		CommandHeader
		Headers []sipstage.Header
	}
	// AnswerCallCmd answers an inbound call with 200 OK.
	AnswerCallCmd struct {
		CommandHeader
		Headers []sipstage.Header
	}
	// RejectCallCmd rejects an inbound call with a final 3xx-6xx response.
	RejectCallCmd struct {
		CommandHeader
		Code    int
		Reason  string
		Headers []sipstage.Header
	}
	// IgnoreCallCmd keeps an inbound call open after 100 Trying without a final response.
	IgnoreCallCmd struct {
		CommandHeader
	}
	// ChallengeCallCmd sends a 401 or 407 Digest challenge on an inbound call.
	ChallengeCallCmd struct {
		CommandHeader
		Request sipstage.ChallengeRequest
	}
	// HoldCallCmd puts an established call on hold via re-INVITE.
	HoldCallCmd struct {
		CommandHeader
	}
	// UnholdCallCmd resumes an established call from hold via re-INVITE.
	UnholdCallCmd struct {
		CommandHeader
	}
	// ReferCallCmd sends an in-dialog REFER request.
	ReferCallCmd struct {
		CommandHeader
		Request sipstage.ReferRequest
	}
	// RequestCallCmd sends an arbitrary in-dialog SIP request.
	RequestCallCmd struct {
		CommandHeader
		Request sipstage.SIPRequest
	}
	// RespondCallCmd answers an inbound in-dialog SIP request reported by call.request.
	RespondCallCmd struct {
		CommandHeader
		Request sipstage.SIPRespondRequest
	}
	// HangupCallCmd terminates a call with BYE or CANCEL.
	HangupCallCmd struct {
		CommandHeader
		Headers []sipstage.Header
	}
	// MarkMediaCmd queues a named playback marker.
	MarkMediaCmd struct {
		CommandHeader
		Name string
	}
	// ClearMediaCmd drops queued uplink audio.
	ClearMediaCmd struct {
		CommandHeader
	}
	// PlayMediaCmd queues an uploaded audio asset for playback.
	PlayMediaCmd struct {
		CommandHeader
		Request sipstage.PlayRequest
	}
	// DetectSpeechCmd enables or disables speech detection.
	DetectSpeechCmd struct {
		CommandHeader
		Config *audio.SpeechConfig
	}
	// StartRecordingCmd starts stereo WAV recording.
	StartRecordingCmd struct {
		CommandHeader
		Request sipstage.RecordRequest
	}
	// StopRecordingCmd stops stereo WAV recording.
	StopRecordingCmd struct {
		CommandHeader
	}
	// SendDTMFCmd sends DTMF digits via RFC 4733 or SIP INFO.
	SendDTMFCmd struct {
		CommandHeader
		Request sipstage.DTMFRequest
	}
)

// CommandName implements Command.
func (*OpenSessionCmd) CommandName() string { return CmdSessionOpen }

// CommandName implements Command.
func (*ResumeSessionCmd) CommandName() string { return CmdSessionResume }

// CommandName implements Command.
func (*CloseSessionCmd) CommandName() string { return CmdSessionClose }

// CommandName implements Command.
func (*ReserveNumberCmd) CommandName() string { return CmdNumberReserve }

// CommandName implements Command.
func (*ReleaseNumberCmd) CommandName() string { return CmdNumberRelease }

// CommandName implements Command.
func (*RegisterCmd) CommandName() string { return CmdRegistrationRegister }

// CommandName implements Command.
func (*UnregisterCmd) CommandName() string { return CmdRegistrationUnregister }

// CommandName implements Command.
func (*DialCallCmd) CommandName() string { return CmdCallDial }

// CommandName implements Command.
func (*RingCallCmd) CommandName() string { return CmdCallRing }

// CommandName implements Command.
func (*EarlyMediaCallCmd) CommandName() string { return CmdCallEarly }

// CommandName implements Command.
func (*AnswerCallCmd) CommandName() string { return CmdCallAnswer }

// CommandName implements Command.
func (*RejectCallCmd) CommandName() string { return CmdCallReject }

// CommandName implements Command.
func (*IgnoreCallCmd) CommandName() string { return CmdCallIgnore }

// CommandName implements Command.
func (*ChallengeCallCmd) CommandName() string { return CmdCallChallenge }

// CommandName implements Command.
func (*HoldCallCmd) CommandName() string { return CmdCallHold }

// CommandName implements Command.
func (*UnholdCallCmd) CommandName() string { return CmdCallUnhold }

// CommandName implements Command.
func (*ReferCallCmd) CommandName() string { return CmdCallRefer }

// CommandName implements Command.
func (*RequestCallCmd) CommandName() string { return CmdCallRequest }

// CommandName implements Command.
func (*RespondCallCmd) CommandName() string { return CmdCallRespond }

// CommandName implements Command.
func (*HangupCallCmd) CommandName() string { return CmdCallHangup }

// CommandName implements Command.
func (*MarkMediaCmd) CommandName() string { return CmdMediaMark }

// CommandName implements Command.
func (*ClearMediaCmd) CommandName() string { return CmdMediaClear }

// CommandName implements Command.
func (*PlayMediaCmd) CommandName() string { return CmdMediaPlay }

// CommandName implements Command.
func (*DetectSpeechCmd) CommandName() string { return CmdSpeechDetect }

// CommandName implements Command.
func (*StartRecordingCmd) CommandName() string { return CmdRecordStart }

// CommandName implements Command.
func (*StopRecordingCmd) CommandName() string { return CmdRecordStop }

// CommandName implements Command.
func (*SendDTMFCmd) CommandName() string { return CmdMediaDTMF }

// SessionInfo is the ack result of session.open and session.resume.
type SessionInfo struct {
	SessionID string                  `json:"session_id"`
	Options   sipstage.SessionOptions `json:"options"`
	// MediaCallID is the call currently carrying audio, if any.
	MediaCallID string `json:"media_call_id,omitempty"`
}

// Internal JSON wire helpers shared by BinaryV1 and JSONV1.

type wireCommand struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	CallID string          `json:"call_id,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type wireSessionResume struct {
	SessionID string `json:"session_id"`
	AfterSeq  uint64 `json:"after_seq"`
}

type wireNumberRelease struct {
	Number string `json:"number"`
}

type wireUnregister struct {
	ID string `json:"id"`
}

type wireCallResponse struct {
	Headers []sipstage.Header `json:"headers,omitempty"`
}

type wireCallReject struct {
	Code    int               `json:"code"`
	Reason  string            `json:"reason,omitempty"`
	Headers []sipstage.Header `json:"headers,omitempty"`
}

type wireMediaMark struct {
	Name string `json:"name"`
}

type wireSpeechDetect struct {
	Config *audio.SpeechConfig `json:"config"`
}

type wireAck struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
}

type wireError struct {
	Type    string `json:"type,omitempty"`
	ID      string `json:"id,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeJSONParams(cmdType string, raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("protocol: %s params: %w: %w", cmdType, sipstage.ErrInvalidArgument, err)
	}
	return nil
}

func marshalCommandJSON(cmd Command) ([]byte, error) {
	wc := wireCommand{
		ID:     cmd.CommandID(),
		Type:   cmd.CommandName(),
		CallID: cmd.CommandCallID(),
	}
	var params any
	switch c := cmd.(type) {
	case *OpenSessionCmd:
		params = c.Options
	case *ResumeSessionCmd:
		params = wireSessionResume{SessionID: c.SessionID, AfterSeq: c.AfterSeq}
	case *CloseSessionCmd, *ClearMediaCmd, *StopRecordingCmd, *IgnoreCallCmd, *HoldCallCmd, *UnholdCallCmd:
	case *ReserveNumberCmd:
		params = c.Request
	case *ReleaseNumberCmd:
		params = wireNumberRelease{Number: c.Number}
	case *RegisterCmd:
		params = c.Request
	case *UnregisterCmd:
		params = wireUnregister{ID: c.ID}
	case *DialCallCmd:
		params = c.Request
	case *RingCallCmd:
		params = wireCallResponse{Headers: c.Headers}
	case *EarlyMediaCallCmd:
		params = wireCallResponse{Headers: c.Headers}
	case *AnswerCallCmd:
		params = wireCallResponse{Headers: c.Headers}
	case *RejectCallCmd:
		params = wireCallReject{Code: c.Code, Reason: c.Reason, Headers: c.Headers}
	case *ChallengeCallCmd:
		params = c.Request
	case *ReferCallCmd:
		params = c.Request
	case *RequestCallCmd:
		params = c.Request
	case *RespondCallCmd:
		params = c.Request
	case *HangupCallCmd:
		params = wireCallResponse{Headers: c.Headers}
	case *MarkMediaCmd:
		params = wireMediaMark{Name: c.Name}
	case *PlayMediaCmd:
		params = c.Request
	case *DetectSpeechCmd:
		params = wireSpeechDetect{Config: c.Config}
	case *StartRecordingCmd:
		params = c.Request
	case *SendDTMFCmd:
		params = c.Request
	default:
		return nil, fmt.Errorf("%w %q: %w", ErrUnknownCommand, cmd.CommandName(), sipstage.ErrInvalidArgument)
	}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("protocol: encode %s: %w", wc.Type, err)
		}
		wc.Params = raw
	}
	raw, err := json.Marshal(wc)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode %s: %w", wc.Type, err)
	}
	return raw, nil
}

func decodeCommandJSON(raw []byte) (Command, error) {
	var wc wireCommand
	if err := json.Unmarshal(raw, &wc); err != nil {
		return nil, fmt.Errorf("protocol: decode command: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	return decodeWireCommand(wc)
}

func decodeWireCommand(wc wireCommand) (Command, error) {
	hdr := CommandHeader{ID: wc.ID, CallID: wc.CallID}
	switch wc.Type {
	case CmdSessionOpen:
		cmd := &OpenSessionCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Options)
	case CmdSessionResume:
		var p wireSessionResume
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &ResumeSessionCmd{CommandHeader: hdr, SessionID: p.SessionID, AfterSeq: p.AfterSeq}, nil
	case CmdSessionClose:
		return &CloseSessionCmd{CommandHeader: hdr}, nil
	case CmdNumberReserve:
		cmd := &ReserveNumberCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdNumberRelease:
		var p wireNumberRelease
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &ReleaseNumberCmd{CommandHeader: hdr, Number: p.Number}, nil
	case CmdRegistrationRegister:
		cmd := &RegisterCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdRegistrationUnregister:
		var p wireUnregister
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &UnregisterCmd{CommandHeader: hdr, ID: p.ID}, nil
	case CmdCallDial:
		cmd := &DialCallCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdCallRing:
		var p wireCallResponse
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &RingCallCmd{CommandHeader: hdr, Headers: p.Headers}, nil
	case CmdCallEarly:
		var p wireCallResponse
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &EarlyMediaCallCmd{CommandHeader: hdr, Headers: p.Headers}, nil
	case CmdCallAnswer:
		var p wireCallResponse
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &AnswerCallCmd{CommandHeader: hdr, Headers: p.Headers}, nil
	case CmdCallReject:
		var p wireCallReject
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &RejectCallCmd{CommandHeader: hdr, Code: p.Code, Reason: p.Reason, Headers: p.Headers}, nil
	case CmdCallIgnore:
		return &IgnoreCallCmd{CommandHeader: hdr}, nil
	case CmdCallChallenge:
		cmd := &ChallengeCallCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdCallHold:
		return &HoldCallCmd{CommandHeader: hdr}, nil
	case CmdCallUnhold:
		return &UnholdCallCmd{CommandHeader: hdr}, nil
	case CmdCallRefer:
		cmd := &ReferCallCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdCallRequest:
		cmd := &RequestCallCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdCallRespond:
		cmd := &RespondCallCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdCallHangup:
		var p wireCallResponse
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &HangupCallCmd{CommandHeader: hdr, Headers: p.Headers}, nil
	case CmdMediaMark:
		var p wireMediaMark
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &MarkMediaCmd{CommandHeader: hdr, Name: p.Name}, nil
	case CmdMediaClear:
		return &ClearMediaCmd{CommandHeader: hdr}, nil
	case CmdMediaPlay:
		cmd := &PlayMediaCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdSpeechDetect:
		var p wireSpeechDetect
		if err := decodeJSONParams(wc.Type, wc.Params, &p); err != nil {
			return nil, err
		}
		return &DetectSpeechCmd{CommandHeader: hdr, Config: p.Config}, nil
	case CmdRecordStart:
		cmd := &StartRecordingCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	case CmdRecordStop:
		return &StopRecordingCmd{CommandHeader: hdr}, nil
	case CmdMediaDTMF:
		cmd := &SendDTMFCmd{CommandHeader: hdr}
		return cmd, decodeJSONParams(wc.Type, wc.Params, &cmd.Request)
	default:
		return nil, fmt.Errorf("%w %q: %w", ErrUnknownCommand, wc.Type, sipstage.ErrInvalidArgument)
	}
}

// MarshalEventJSON encodes a platform event as JSON with "type" as its first
// field (used by both wire codecs and the REST event log endpoint).
func MarshalEventJSON(e sipstage.Event) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode %s: %w", e.Kind(), err)
	}
	payload := make([]byte, 0, len(raw)+len(e.Kind())+10)
	payload = append(payload, `{"type":`...)
	payload = strconv.AppendQuote(payload, e.Kind())
	payload = append(payload, ',')
	payload = append(payload, raw[1:]...)
	return payload, nil
}

// UnmarshalEventJSON decodes a platform event JSON object carrying a "type"
// discriminator (as returned by the REST event log endpoint).
func UnmarshalEventJSON(payload []byte) (sipstage.Event, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return nil, fmt.Errorf("protocol: decode event: %w", err)
	}
	e, ok := sipstage.NewEvent(head.Type)
	if !ok {
		return nil, fmt.Errorf("protocol: unknown event type %q", head.Type)
	}
	if err := json.Unmarshal(payload, e); err != nil {
		return nil, fmt.Errorf("protocol: decode %s: %w", head.Type, err)
	}
	return e, nil
}

func marshalAckJSON(id string, result any) ([]byte, error) {
	ack := wireAck{Type: KindAck, ID: id}
	if result != nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("protocol: encode ack: %w", err)
		}
		ack.Result = raw
	}
	raw, err := json.Marshal(ack)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode ack: %w", err)
	}
	return raw, nil
}

func decodeEventOrAckJSON(payload []byte) (ServerMessage, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return nil, fmt.Errorf("protocol: decode event: %w", err)
	}
	if head.Type == KindAck {
		var ack wireAck
		if err := json.Unmarshal(payload, &ack); err != nil {
			return nil, fmt.Errorf("protocol: decode ack: %w", err)
		}
		raw := append(json.RawMessage(nil), ack.Result...)
		return AckMessage{
			ID: ack.ID,
			decode: func(dst any) error {
				if len(raw) == 0 || string(raw) == "null" {
					return nil
				}
				return json.Unmarshal(raw, dst)
			},
		}, nil
	}
	e, err := UnmarshalEventJSON(payload)
	if err != nil {
		return nil, err
	}
	return EventMessage{Event: e}, nil
}
