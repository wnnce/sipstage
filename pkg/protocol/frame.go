// Package protocol is the sipstage wire format (docs/protocol.md): binary
// frames carried in WebSocket binary messages. Audio travels as raw frames;
// commands, events, acks and errors as JSON frames.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Subprotocol is negotiated with Sec-WebSocket-Protocol.
const Subprotocol = "sipstage.v1"

// HeaderSize is the size of the frame header.
const HeaderSize = 8

// Frame magic: "SP".
const (
	magic0 = 'S'
	magic1 = 'P'
)

// FrameType identifies a frame.
type FrameType byte

// Frame types.
const (
	TypeAudio   FrameType = 0x01
	TypeCommand FrameType = 0x02
	TypeEvent   FrameType = 0x03
	TypeError   FrameType = 0x04
)

// Encoding of a frame payload.
type Encoding byte

// Encodings.
const (
	EncodingRaw  Encoding = 0x00
	EncodingJSON Encoding = 0x01
)

// Frame errors.
var (
	ErrShortFrame    = errors.New("protocol: frame shorter than its header")
	ErrBadMagic      = errors.New("protocol: bad magic")
	ErrSizeMismatch  = errors.New("protocol: payload size mismatch")
	ErrShortAudio    = errors.New("protocol: audio payload shorter than its header")
	ErrUnknownFormat = errors.New("protocol: unknown audio format")
)

// Frame is one decoded message. Payload aliases the decoded buffer.
type Frame struct {
	Type     FrameType
	Encoding Encoding
	Payload  []byte
}

// Header returns the 8-byte header of f.
func (f Frame) Header() []byte {
	h := make([]byte, HeaderSize)
	h[0], h[1], h[2], h[3] = magic0, magic1, byte(f.Type), byte(f.Encoding)
	binary.BigEndian.PutUint32(h[4:], uint32(len(f.Payload))) //nolint:gosec // G115: payloads are far below 4 GiB
	return h
}

// Marshal returns header and payload in one buffer.
func (f Frame) Marshal() []byte {
	return append(f.Header(), f.Payload...)
}

// Decode parses one frame. The payload is not copied.
func Decode(b []byte) (Frame, error) {
	if len(b) < HeaderSize {
		return Frame{}, ErrShortFrame
	}
	if b[0] != magic0 || b[1] != magic1 {
		return Frame{}, ErrBadMagic
	}
	if int(binary.BigEndian.Uint32(b[4:8])) != len(b)-HeaderSize {
		return Frame{}, ErrSizeMismatch
	}
	return Frame{Type: FrameType(b[2]), Encoding: Encoding(b[3]), Payload: b[HeaderSize:]}, nil
}

// AudioHeaderSize is the size of the header at the start of an audio payload.
const AudioHeaderSize = 16

var formatCodes = map[sipstage.AudioFormat]byte{
	sipstage.AudioPCM8k:  0x01,
	sipstage.AudioPCM16k: 0x02,
	sipstage.AudioPCMU:   0x03,
	sipstage.AudioPCMA:   0x04,
}

// AudioPrefixSize is what precedes the data in an encoded audio frame: the
// frame header and the audio header.
const AudioPrefixSize = HeaderSize + AudioHeaderSize

// AudioPrefix encodes what precedes f.Data in its audio frame, so the frame
// can be written as the prefix followed by the data, without copying it.
func AudioPrefix(f sipstage.AudioFrame) ([AudioPrefixSize]byte, error) {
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

// AudioFrame encodes an audio frame, copying the data.
func AudioFrame(f sipstage.AudioFrame) (Frame, error) {
	p, err := AudioPrefix(f)
	if err != nil {
		return Frame{}, err
	}
	payload := append(p[HeaderSize:AudioPrefixSize:AudioPrefixSize], f.Data...)
	return Frame{Type: TypeAudio, Encoding: EncodingRaw, Payload: payload}, nil
}

// DecodeAudio parses the payload of an audio frame. Data aliases payload.
func DecodeAudio(payload []byte) (sipstage.AudioFrame, error) {
	if len(payload) < AudioHeaderSize {
		return sipstage.AudioFrame{}, ErrShortAudio
	}
	h := [AudioHeaderSize]byte(payload[:AudioHeaderSize])
	f := sipstage.AudioFrame{
		At:           time.Duration(binary.BigEndian.Uint64(h[0:])), //nolint:gosec // G115: wire value is a duration
		RTPTimestamp: binary.BigEndian.Uint32(h[8:]),
		Seq:          binary.BigEndian.Uint16(h[12:]),
		Flags:        sipstage.FrameFlags(h[14]),
		Data:         payload[AudioHeaderSize:],
	}
	for format, code := range formatCodes {
		if code == h[15] {
			f.Format = format
			return f, nil
		}
	}
	return sipstage.AudioFrame{}, fmt.Errorf("%w: 0x%02x", ErrUnknownFormat, h[15])
}
