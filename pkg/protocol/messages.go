package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Command types.
const (
	CmdSessionOpen   = "session.open"
	CmdSessionResume = "session.resume"
	CmdSessionClose  = "session.close"
	CmdNumberReserve = "number.reserve"
	CmdNumberRelease = "number.release"
	CmdCallDial      = "call.dial"
	CmdCallRing      = "call.ring"
	CmdCallEarly     = "call.early_media"
	CmdCallAnswer    = "call.answer"
	CmdCallReject    = "call.reject"
	CmdCallHangup    = "call.hangup"
	CmdMediaMark     = "media.mark"
	CmdMediaClear    = "media.clear"
	CmdMediaPlay     = "media.play"
	CmdSpeechDetect  = "media.speech_detect"
	CmdRecordStart   = "media.record_start"
	CmdRecordStop    = "media.record_stop"
	CmdMediaDTMF     = "media.dtmf"
)

// Command is sent by the consumer. Params depend on Type.
type Command struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	CallID string          `json:"call_id,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Command parameters.
type (
	// SessionResume resumes a detached session.
	SessionResume struct {
		SessionID string `json:"session_id"`
		AfterSeq  uint64 `json:"after_seq"`
	}
	// NumberRelease frees a number.
	NumberRelease struct {
		Number string `json:"number"`
	}
	// CallResponse carries headers for call.ring, call.early_media,
	// call.answer and call.hangup.
	CallResponse struct {
		Headers []sipstage.Header `json:"headers,omitempty"`
	}
	// CallReject carries a final response.
	CallReject struct {
		Code    int               `json:"code"`
		Reason  string            `json:"reason,omitempty"`
		Headers []sipstage.Header `json:"headers,omitempty"`
	}
	// MediaMark names a marker.
	MediaMark struct {
		Name string `json:"name"`
	}
	// SpeechDetect enables detection; a null config disables it.
	SpeechDetect struct {
		Config *audio.SpeechConfig `json:"config"`
	}
)

// SessionInfo is the ack result of session.open and session.resume.
type SessionInfo struct {
	SessionID string                  `json:"session_id"`
	Options   sipstage.SessionOptions `json:"options"`
	// MediaCallID is the call currently carrying audio, if any.
	MediaCallID string `json:"media_call_id,omitempty"`
}

// KindAck is the event type of a command acknowledgement.
const KindAck = "ack"

// Ack answers a successful command.
type Ack struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Error answers a failed command (ID set) or reports a protocol error.
type Error struct {
	ID      string `json:"id,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Err converts the wire error to a sipstage.Error so errors.Is works.
func (e Error) Err() error { return &sipstage.Error{Code: e.Code, Message: e.Message} }

// JSONFrame encodes v as a JSON frame of type t.
func JSONFrame(t FrameType, v any) (Frame, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return Frame{}, fmt.Errorf("protocol: encode: %w", err)
	}
	return Frame{Type: t, Encoding: EncodingJSON, Payload: raw}, nil
}

// EventFrame encodes a platform event: the event's own fields plus "type".
func EventFrame(e sipstage.Event) (Frame, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return Frame{}, fmt.Errorf("protocol: encode %s: %w", e.Kind(), err)
	}
	// Every event has at least "seq", so raw is a non-empty object: splice
	// the type in as its first field.
	payload := make([]byte, 0, len(raw)+len(e.Kind())+10)
	payload = append(payload, `{"type":`...)
	payload = strconv.AppendQuote(payload, e.Kind())
	payload = append(payload, ',')
	payload = append(payload, raw[1:]...)
	return Frame{Type: TypeEvent, Encoding: EncodingJSON, Payload: payload}, nil
}

// AckFrame encodes an acknowledgement with an optional result.
func AckFrame(id string, result any) (Frame, error) {
	ack := Ack{Type: KindAck, ID: id}
	if result != nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return Frame{}, fmt.Errorf("protocol: encode ack: %w", err)
		}
		ack.Result = raw
	}
	return JSONFrame(TypeEvent, ack)
}

// ErrorFrame encodes err as an error frame for command id.
func ErrorFrame(id string, err error) Frame {
	f, _ := JSONFrame(TypeError, Error{ID: id, Code: sipstage.CodeOf(err), Message: err.Error()})
	return f
}

// DecodeEventPayload decodes an event frame payload into either an Ack or a
// sipstage.Event.
func DecodeEventPayload(payload []byte) (*Ack, sipstage.Event, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return nil, nil, fmt.Errorf("protocol: decode event: %w", err)
	}
	if head.Type == KindAck {
		var ack Ack
		if err := json.Unmarshal(payload, &ack); err != nil {
			return nil, nil, fmt.Errorf("protocol: decode ack: %w", err)
		}
		return &ack, nil, nil
	}
	e, ok := sipstage.NewEvent(head.Type)
	if !ok {
		return nil, nil, fmt.Errorf("protocol: unknown event type %q", head.Type)
	}
	if err := json.Unmarshal(payload, e); err != nil {
		return nil, nil, fmt.Errorf("protocol: decode %s: %w", head.Type, err)
	}
	return nil, e, nil
}

// DecodeParams decodes command parameters into v. Missing params decode to
// the zero value.
func DecodeParams(c Command, v any) error {
	if len(c.Params) == 0 || string(c.Params) == "null" {
		return nil
	}
	if err := json.Unmarshal(c.Params, v); err != nil {
		return fmt.Errorf("protocol: %s params: %w: %w", c.Type, sipstage.ErrInvalidArgument, err)
	}
	return nil
}

// ErrUnknownCommand is returned for unsupported command types.
var ErrUnknownCommand = errors.New("protocol: unknown command")
