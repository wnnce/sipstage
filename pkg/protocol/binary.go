package protocol

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// SubprotocolBinaryV1 is the Sec-WebSocket-Protocol token for the binary codec.
const SubprotocolBinaryV1 = "sipstage.v1"

// Binary frame layout constants (docs/protocol.md).
const (
	HeaderSize      = 8
	AudioHeaderSize = 16
	AudioPrefixSize = HeaderSize + AudioHeaderSize

	magic0 = 'S'
	magic1 = 'P'
)

// FrameType identifies a binary frame.
type FrameType byte

// Frame types.
const (
	TypeAudio   FrameType = 0x01
	TypeCommand FrameType = 0x02
	TypeEvent   FrameType = 0x03
	TypeError   FrameType = 0x04
)

// Encoding of a binary frame payload.
type Encoding byte

// Frame encodings.
const (
	EncodingRaw  Encoding = 0x00
	EncodingJSON Encoding = 0x01
)

var formatCodes = map[sipstage.AudioFormat]byte{
	sipstage.AudioPCM8k:  0x01,
	sipstage.AudioPCM16k: 0x02,
	sipstage.AudioPCMU:   0x03,
	sipstage.AudioPCMA:   0x04,
}

var codeFormats = map[byte]sipstage.AudioFormat{
	0x01: sipstage.AudioPCM8k,
	0x02: sipstage.AudioPCM16k,
	0x03: sipstage.AudioPCMU,
	0x04: sipstage.AudioPCMA,
}

// binaryV1 implements the "sipstage.v1" binary WebSocket codec.
// It is stateless and safe for concurrent writes.
type binaryV1 struct{}

// NewBinaryV1 returns a Codec for the "sipstage.v1" binary protocol.
func NewBinaryV1() Codec { return binaryV1{} }

func (binaryV1) Subprotocol() string { return SubprotocolBinaryV1 }

func (binaryV1) DecodeClient(op Opcode, data []byte) (ClientMessage, error) {
	if op != OpcodeBinary {
		return nil, fmt.Errorf("%w: binary frames only: %w", ErrUnexpectedOp, sipstage.ErrInvalidArgument)
	}
	typ, enc, payload, err := splitBinaryFrame(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sipstage.ErrInvalidArgument, err)
	}
	switch typ {
	case TypeAudio:
		if enc != EncodingRaw {
			return nil, fmt.Errorf("%w: 0x%02x: %w", ErrBadEncoding, byte(enc), sipstage.ErrInvalidArgument)
		}
		f, err := decodeBinaryAudio(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", sipstage.ErrInvalidArgument, err)
		}
		return AudioMessage{Frame: f}, nil
	case TypeCommand:
		if enc != EncodingJSON {
			return nil, fmt.Errorf("%w: 0x%02x: %w", ErrBadEncoding, byte(enc), sipstage.ErrInvalidArgument)
		}
		return decodeCommandJSON(payload)
	default:
		return nil, fmt.Errorf("protocol: unexpected frame type 0x%02x: %w", byte(typ), sipstage.ErrInvalidArgument)
	}
}

func (binaryV1) DecodeServer(op Opcode, data []byte) (ServerMessage, error) {
	if op != OpcodeBinary {
		return nil, fmt.Errorf("%w: binary frames only", ErrUnexpectedOp)
	}
	typ, enc, payload, err := splitBinaryFrame(data)
	if err != nil {
		return nil, err
	}
	switch typ {
	case TypeAudio:
		if enc != EncodingRaw {
			return nil, fmt.Errorf("%w: 0x%02x", ErrBadEncoding, byte(enc))
		}
		f, err := decodeBinaryAudio(payload)
		if err != nil {
			return nil, err
		}
		return AudioMessage{Frame: f}, nil
	case TypeEvent:
		if enc != EncodingJSON {
			return nil, fmt.Errorf("%w: 0x%02x", ErrBadEncoding, byte(enc))
		}
		return decodeEventOrAckJSON(payload)
	case TypeError:
		if enc != EncodingJSON {
			return nil, fmt.Errorf("%w: 0x%02x", ErrBadEncoding, byte(enc))
		}
		var e ErrorMessage
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, fmt.Errorf("protocol: decode error: %w", err)
		}
		return e, nil
	default:
		return nil, fmt.Errorf("protocol: unexpected frame type 0x%02x", byte(typ))
	}
}

func (binaryV1) WriteCommand(w Writer, cmd Command) error {
	payload, err := marshalCommandJSON(cmd)
	if err != nil {
		return err
	}
	return w.Write(binaryJSONPacket(TypeCommand, payload))
}

func (binaryV1) WriteEvent(w Writer, e sipstage.Event) error {
	payload, err := MarshalEventJSON(e)
	if err != nil {
		return err
	}
	return w.Write(binaryJSONPacket(TypeEvent, payload))
}

func (binaryV1) WriteAck(w Writer, id string, result any) error {
	payload, err := marshalAckJSON(id, result)
	if err != nil {
		return err
	}
	return w.Write(binaryJSONPacket(TypeEvent, payload))
}

func (binaryV1) WriteError(w Writer, id string, err error) error {
	payload, _ := json.Marshal(wireError{ID: id, Code: sipstage.CodeOf(err), Message: err.Error()})
	return w.Write(binaryJSONPacket(TypeError, payload))
}

func (binaryV1) WriteAudio(w Writer, f sipstage.AudioFrame) error {
	prefix, err := binaryAudioPrefix(f)
	if err != nil {
		return err
	}
	return w.Write(Packet{Op: OpcodeBinary, Head: prefix, HeadLen: AudioPrefixSize, Body: f.Data})
}

func binaryJSONPacket(t FrameType, payload []byte) Packet {
	p := Packet{Op: OpcodeBinary, HeadLen: HeaderSize, Body: payload}
	p.Head[0], p.Head[1], p.Head[2], p.Head[3] = magic0, magic1, byte(t), byte(EncodingJSON)
	binary.BigEndian.PutUint32(p.Head[4:], uint32(len(payload))) //nolint:gosec // G115: payloads are far below 4 GiB
	return p
}

func splitBinaryFrame(b []byte) (FrameType, Encoding, []byte, error) {
	if len(b) < HeaderSize {
		return 0, 0, nil, ErrShortFrame
	}
	if b[0] != magic0 || b[1] != magic1 {
		return 0, 0, nil, ErrBadMagic
	}
	if int(binary.BigEndian.Uint32(b[4:8])) != len(b)-HeaderSize {
		return 0, 0, nil, ErrSizeMismatch
	}
	return FrameType(b[2]), Encoding(b[3]), b[HeaderSize:], nil
}

func binaryAudioPrefix(f sipstage.AudioFrame) ([AudioPrefixSize]byte, error) {
	var p [AudioPrefixSize]byte
	code, ok := formatCodes[f.Format]
	if !ok {
		return p, fmt.Errorf("%w: %q", ErrUnknownFormat, f.Format)
	}
	p[0], p[1], p[2], p[3] = magic0, magic1, byte(TypeAudio), byte(EncodingRaw)
	binary.BigEndian.PutUint32(p[4:], uint32(AudioHeaderSize+len(f.Data))) //nolint:gosec // G115: frames are far below 4 GiB
	a := p[HeaderSize:]
	binary.BigEndian.PutUint64(a[0:], uint64(f.At)) //nolint:gosec // G115: At is never negative
	binary.BigEndian.PutUint32(a[8:], f.RTPTimestamp)
	binary.BigEndian.PutUint16(a[12:], f.Seq)
	a[14] = byte(f.Flags)
	a[15] = code
	return p, nil
}

func decodeBinaryAudio(payload []byte) (sipstage.AudioFrame, error) {
	if len(payload) < AudioHeaderSize {
		return sipstage.AudioFrame{}, ErrShortAudio
	}
	h := [AudioHeaderSize]byte(payload[:AudioHeaderSize])
	format, ok := codeFormats[h[15]]
	if !ok {
		return sipstage.AudioFrame{}, fmt.Errorf("%w: 0x%02x", ErrUnknownFormat, h[15])
	}
	return sipstage.AudioFrame{
		At:           time.Duration(binary.BigEndian.Uint64(h[0:])), //nolint:gosec // G115: wire value is a duration
		RTPTimestamp: binary.BigEndian.Uint32(h[8:]),
		Seq:          binary.BigEndian.Uint16(h[12:]),
		Flags:        sipstage.FrameFlags(h[14]),
		Format:       format,
		Data:         payload[AudioHeaderSize:],
	}, nil
}
