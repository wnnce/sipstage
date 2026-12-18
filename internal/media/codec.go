package media

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/emiago/diago/media"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// codec converts between samples and one RTP payload format. Each direction
// of a call has its own, as some codecs keep state between frames.
type codec interface {
	// decode appends the samples of payload to dst.
	decode(dst []int16, payload []byte) []int16
	// encode appends the encoding of samples to dst.
	encode(dst []byte, samples []int16) []byte
}

// codecSpec is a codec the platform can negotiate.
type codecSpec struct {
	// name is the codec in events and options, e.g. PCMA.
	name string
	// sdp describes the codec to diago. Its SampleRate is the RTP clock
	// rate, which is not always the audio rate.
	sdp media.Codec
	// rate is the audio sample rate.
	rate int
	// samplesPerByte is how many samples one payload byte decodes to.
	samplesPerByte int
	// passthrough is the downlink format of an undecoded payload, if any.
	passthrough sipstage.AudioFormat
	// stateless is true when encoding silence always produces the same payload.
	stateless bool
	newCodec  func() codec
}

var codecSpecs = []codecSpec{
	{
		name: sipstage.CodecPCMA, sdp: media.CodecAudioAlaw, rate: audio.Rate8k, samplesPerByte: 1,
		passthrough: sipstage.AudioPCMA, stateless: true, newCodec: func() codec { return alawCodec },
	},
	{
		name: sipstage.CodecPCMU, sdp: media.CodecAudioUlaw, rate: audio.Rate8k, samplesPerByte: 1,
		passthrough: sipstage.AudioPCMU, stateless: true, newCodec: func() codec { return ulawCodec },
	},
	{
		// The RTP clock of G.722 is 8000 Hz although the audio is 16 kHz (RFC 3551 4.5.2).
		name: sipstage.CodecG722, sdp: media.CodecAudioG722, rate: audio.Rate16k, samplesPerByte: 2,
		newCodec: func() codec { return newG722() },
	},
}

// sdpCodecs lists the codecs to offer for a preference, then telephone-event.
func sdpCodecs(names []string) ([]media.Codec, error) {
	if len(names) == 0 {
		names = sipstage.DefaultCodecs()
	}
	out := make([]media.Codec, 0, len(names)+1)
	for _, name := range names {
		spec, ok := lookupCodec(name)
		if !ok {
			return nil, fmt.Errorf("media: unsupported codec %s", name)
		}
		out = append(out, spec.sdp)
	}
	return append(out, media.CodecTelephoneEvent8000), nil
}

// pickCodec returns the first codec of the preference that the offer
// contains. A format matches by its rtpmap name, or by its static payload
// type when it has no rtpmap.
func pickCodec(offer audioDesc, names []string) (codecSpec, bool) {
	if len(names) == 0 {
		names = sipstage.DefaultCodecs()
	}
	for _, name := range names {
		spec, ok := lookupCodec(name)
		if !ok {
			continue
		}
		static := strconv.Itoa(int(spec.sdp.PayloadType))
		for _, f := range offer.formats {
			if enc, mapped := offer.encodings[f]; mapped && strings.EqualFold(enc, spec.name) || !mapped && f == static {
				return spec, true
			}
		}
	}
	return codecSpec{}, false
}

// lookupCodec finds a codec by name, in any case.
func lookupCodec(name string) (codecSpec, bool) {
	for _, c := range codecSpecs {
		if strings.EqualFold(c.name, name) {
			return c, true
		}
	}
	return codecSpec{}, false
}

// frameSamples is the number of samples in one 20 ms frame.
func (c codecSpec) frameSamples() int { return audio.SamplesPerFrame(c.rate) }

// decodeFrame decodes payload into a pooled buffer.
func decodeFrame(c codec, spec codecSpec, payload []byte) *buf.Buffer[int16] {
	b := buf.Get[int16](len(payload) * spec.samplesPerByte)
	b.Resize(len(c.decode(b.Data()[:0], payload)))
	return b
}

// txResampler decodes uplink frames to the call's sample rate, keeping
// half-band FIR state across consecutive frames and fusing PCM16LE decoding
// with resampling to avoid intermediate pooled buffers.
type txResampler struct {
	mu   sync.Mutex
	up   audio.Upsampler2x
	down audio.Downsampler2x
}

func (r *txResampler) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.up.Reset()
	r.down.Reset()
}

// toSamples decodes an uplink frame into samples at rate, in a pooled buffer.
func (r *txResampler) toSamples(f sipstage.AudioFrame, rate int) (*buf.Buffer[int16], error) {
	switch f.Format {
	case sipstage.AudioPCM8k:
		switch rate {
		case audio.Rate8k:
			return pcmSamples(f.Data), nil
		case audio.Rate16k:
			r.mu.Lock()
			defer r.mu.Unlock()
			b := buf.Get[int16]((len(f.Data) / 2) * 2)
			b.Resize(len(r.up.ProcessFromPCM16LE(b.Data()[:0], f.Data)))
			return b, nil
		}
	case sipstage.AudioPCM16k:
		switch rate {
		case audio.Rate16k:
			return pcmSamples(f.Data), nil
		case audio.Rate8k:
			r.mu.Lock()
			defer r.mu.Unlock()
			b := buf.Get[int16](len(f.Data) / 4)
			b.Resize(len(r.down.ProcessFromPCM16LE(b.Data()[:0], f.Data)))
			return b, nil
		}
	case sipstage.AudioPCMA, sipstage.AudioPCMU:
		c, spec := alawCodec, codecSpecs[0]
		if f.Format == sipstage.AudioPCMU {
			c, spec = ulawCodec, codecSpecs[1]
		}
		b := decodeFrame(c, spec, f.Data)
		switch rate {
		case audio.Rate8k:
			return b, nil
		case audio.Rate16k:
			r.mu.Lock()
			defer r.mu.Unlock()
			out := buf.Get[int16](2 * b.Len())
			out.Resize(len(r.up.Process(out.Data()[:0], b.Data())))
			b.Release()
			return out, nil
		}
	default:
		return nil, fmt.Errorf("media: uplink format %q: %w", f.Format, sipstage.ErrInvalidArgument)
	}
	panic(fmt.Sprintf("media: no resampling from %q to %d Hz", f.Format, rate))
}

// clipAt returns a clip's samples at rate. Clips are not pooled.
func clipAt(c port.Clip, rate int) []int16 {
	switch {
	case c.Rate == rate:
		return c.Samples
	case c.Rate == 2*rate:
		return audio.Downsample2x(nil, c.Samples)
	case 2*c.Rate == rate:
		return audio.Upsample2x(nil, c.Samples)
	}
	panic(fmt.Sprintf("media: no resampling from %d to %d Hz", c.Rate, rate))
}

// pcmSamples decodes little-endian PCM16 into a pooled buffer.
func pcmSamples(data []byte) *buf.Buffer[int16] {
	b := buf.Get[int16](len(data) / 2)
	b.Resize(len(audio.DecodePCM16LE(b.Data()[:0], data)))
	return b
}
