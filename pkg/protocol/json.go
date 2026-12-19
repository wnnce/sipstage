package protocol

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// SubprotocolJSONV1 is the Sec-WebSocket-Protocol token for the JSON text
// codec with base64-encoded audio frames.
const SubprotocolJSONV1 = "sipstage.v1.json"

type wireJSONAudio struct {
	Type         string               `json:"type"`
	At           time.Duration        `json:"ts_ns,omitempty"`
	RTPTimestamp uint32               `json:"rtp_ts,omitempty"`
	Seq          uint16               `json:"seq,omitempty"`
	Flags        sipstage.FrameFlags  `json:"flags,omitempty"`
	Format       sipstage.AudioFormat `json:"format"`
	Data         string               `json:"data"`
}

// jsonV1 implements the "sipstage.v1.json" text WebSocket codec: every message
// is a UTF-8 JSON object with a "type" field and audio payloads are base64.
type jsonV1 struct{}

// NewJSONV1 returns a Codec for the "sipstage.v1.json" text JSON protocol.
func NewJSONV1() Codec { return jsonV1{} }

func (jsonV1) Subprotocol() string { return SubprotocolJSONV1 }

func (jsonV1) DecodeClient(op Opcode, data []byte) (ClientMessage, error) {
	if op != OpcodeText {
		return nil, fmt.Errorf("%w: text frames only: %w", ErrUnexpectedOp, sipstage.ErrInvalidArgument)
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("protocol: decode json: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	if head.Type == KindAudio {
		f, err := decodeJSONAudio(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", sipstage.ErrInvalidArgument, err)
		}
		return AudioMessage{Frame: f}, nil
	}
	return decodeCommandJSON(data)
}

func (jsonV1) DecodeServer(op Opcode, data []byte) (ServerMessage, error) {
	if op != OpcodeText {
		return nil, fmt.Errorf("%w: text frames only", ErrUnexpectedOp)
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("protocol: decode json: %w", err)
	}
	switch head.Type {
	case KindAudio:
		f, err := decodeJSONAudio(data)
		if err != nil {
			return nil, err
		}
		return AudioMessage{Frame: f}, nil
	case KindError:
		var e ErrorMessage
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("protocol: decode error: %w", err)
		}
		return e, nil
	default:
		return decodeEventOrAckJSON(data)
	}
}

func (jsonV1) WriteCommand(w Writer, cmd Command) error {
	payload, err := marshalCommandJSON(cmd)
	if err != nil {
		return err
	}
	return w.Write(Packet{Op: OpcodeText, Body: payload})
}

func (jsonV1) WriteEvent(w Writer, e sipstage.Event) error {
	payload, err := MarshalEventJSON(e)
	if err != nil {
		return err
	}
	return w.Write(Packet{Op: OpcodeText, Body: payload})
}

func (jsonV1) WriteAck(w Writer, id string, result any) error {
	payload, err := marshalAckJSON(id, result)
	if err != nil {
		return err
	}
	return w.Write(Packet{Op: OpcodeText, Body: payload})
}

func (jsonV1) WriteError(w Writer, id string, err error) error {
	payload, _ := json.Marshal(wireError{Type: KindError, ID: id, Code: sipstage.CodeOf(err), Message: err.Error()})
	return w.Write(Packet{Op: OpcodeText, Body: payload})
}

func (jsonV1) WriteAudio(w Writer, f sipstage.AudioFrame) error {
	if _, ok := formatCodes[f.Format]; !ok {
		return fmt.Errorf("%w: %q", ErrUnknownFormat, f.Format)
	}
	payload, err := json.Marshal(wireJSONAudio{
		Type:         KindAudio,
		At:           f.At,
		RTPTimestamp: f.RTPTimestamp,
		Seq:          f.Seq,
		Flags:        f.Flags,
		Format:       f.Format,
		Data:         base64.StdEncoding.EncodeToString(f.Data),
	})
	if err != nil {
		return fmt.Errorf("protocol: encode audio: %w", err)
	}
	return w.Write(Packet{Op: OpcodeText, Body: payload})
}

func decodeJSONAudio(data []byte) (sipstage.AudioFrame, error) {
	var wa wireJSONAudio
	if err := json.Unmarshal(data, &wa); err != nil {
		return sipstage.AudioFrame{}, fmt.Errorf("protocol: decode audio: %w", err)
	}
	if _, ok := formatCodes[wa.Format]; !ok {
		return sipstage.AudioFrame{}, fmt.Errorf("%w: %q", ErrUnknownFormat, wa.Format)
	}
	raw, err := base64.StdEncoding.DecodeString(wa.Data)
	if err != nil {
		return sipstage.AudioFrame{}, fmt.Errorf("protocol: decode audio base64: %w", err)
	}
	return sipstage.AudioFrame{
		At:           wa.At,
		RTPTimestamp: wa.RTPTimestamp,
		Seq:          wa.Seq,
		Flags:        wa.Flags,
		Format:       wa.Format,
		Data:         raw,
	}, nil
}
