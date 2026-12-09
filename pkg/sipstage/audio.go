package sipstage

import (
	"fmt"
	"time"

	"github.com/wnnce/sipstage/pkg/buf"
)

// AudioFormat names a sample format on the consumer side.
type AudioFormat string

// Audio formats. PCMU and PCMA are G.711 payloads passed through unchanged.
const (
	AudioNone   AudioFormat = "none"
	AudioPCM8k  AudioFormat = "pcm8k"
	AudioPCM16k AudioFormat = "pcm16k"
	AudioPCMU   AudioFormat = "pcmu"
	AudioPCMA   AudioFormat = "pcma"
	// AudioG711 selects pass-through of whichever G.711 codec was negotiated.
	// Frames then carry AudioPCMU or AudioPCMA.
	AudioG711 AudioFormat = "g711"
)

// ValidateDownlink checks a session downlink format.
func (f AudioFormat) ValidateDownlink() error {
	switch f {
	case "", AudioNone, AudioPCM8k, AudioPCM16k, AudioG711:
		return nil
	}
	return fmt.Errorf("sipstage: unsupported downlink audio format %q", f)
}

// ValidateUplink checks the format of a frame sent by the consumer.
func (f AudioFormat) ValidateUplink() error {
	switch f {
	case AudioPCM8k, AudioPCM16k, AudioPCMU, AudioPCMA:
		return nil
	}
	return fmt.Errorf("sipstage: unsupported uplink audio format %q", f)
}

// FrameFlags qualify a downlink frame.
type FrameFlags uint8

// Frame flags.
const (
	// FlagGap marks a frame preceded by lost packets.
	FlagGap FrameFlags = 1 << iota
	// FlagMarker mirrors the RTP marker bit.
	FlagMarker
	// FlagFilled marks a frame the platform generated (silence), not received.
	FlagFilled
)

// AudioFrame is 20 ms of audio.
type AudioFrame struct {
	// At is the platform time the RTP packet arrived, relative to session
	// start. It is zero on uplink frames.
	At time.Duration
	// RTPTimestamp and Seq come from the RTP header (downlink only).
	RTPTimestamp uint32
	Seq          uint16
	Flags        FrameFlags
	Format       AudioFormat
	// Data holds little-endian PCM16 samples or a G.711 payload. In a frame
	// from the platform it is pooled: valid until Release, and read-only
	// while another holder has it (see Mutable).
	Data []byte

	// buf is the pooled buffer behind Data, if any.
	buf *buf.Buffer[byte]
}

// WithBuffer returns f carrying b: Data becomes b's contents and the frame
// holds b's reference.
func (f AudioFrame) WithBuffer(b *buf.Buffer[byte]) AudioFrame {
	f.buf, f.Data = b, b.Data()
	return f
}

// Retain adds a holder: f stays valid past one Release. It returns f.
func (f AudioFrame) Retain() AudioFrame {
	if f.buf != nil {
		f.buf.Retain()
	}
	return f
}

// Release hands a pooled frame's data back once its last holder is done;
// Data must not be used afterwards. Releasing is optional, an unreleased
// frame is collected, and frames that are not pooled ignore it.
func (f AudioFrame) Release() {
	if f.buf != nil {
		f.buf.Release()
	}
}

// Mutable returns a frame whose Data the caller may write: f itself unless
// it is pooled and shared, in which case Data is copied (copy-on-write) and
// the caller's hold on f is released.
func (f AudioFrame) Mutable() AudioFrame {
	if f.buf == nil {
		return f
	}
	return f.WithBuffer(f.buf.Mutable())
}
