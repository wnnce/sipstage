package media

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/emiago/diago/media"
	"github.com/pion/rtp"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// benchSpeech returns one 20 ms frame of a rich multi-frequency signal
// spanning the dynamic range of speech, so table lookups and quantiser
// branches behave like real audio rather than hitting a single zero slot.
func benchSpeech(rate int) []int16 {
	n := audio.SamplesPerFrame(rate)
	out := make([]int16, n)
	for i := range out {
		t := float64(i) / float64(rate)
		v := 0.35*math.Sin(2*math.Pi*440*t) +
			0.25*math.Sin(2*math.Pi*1310*t) +
			0.20*math.Sin(2*math.Pi*3100*t) +
			0.10*math.Sin(2*math.Pi*5800*t)
		out[i] = int16(v * 24000)
	}
	return out
}

// benchSession is a media session without sockets, for the receive and send
// paths.
func benchSession(b *testing.B, codecName string, downlink sipstage.AudioFormat) *Session {
	b.Helper()
	spec, ok := lookupCodec(codecName)
	if !ok {
		b.Fatalf("unknown codec %s", codecName)
	}
	return &Session{
		ctx:   context.Background(),
		ms:    &media.MediaSession{},
		spec:  spec,
		rx:    spec.newCodec(),
		tx:    spec.newCodec(),
		rxPT:  spec.sdp.PayloadType,
		txPT:  spec.sdp.PayloadType,
		clock: spec.sdp.SampleRate,
		opts: port.MediaOptions{
			Epoch:    time.Now(),
			Downlink: downlink,
			OnFrame:  func(f sipstage.AudioFrame) { f.Release() },
		},
	}
}

// One RTP packet, from the socket to the consumer.
func benchmarkReceive(b *testing.B, codecName string, downlink sipstage.AudioFormat, speech bool) {
	s := benchSession(b, codecName, downlink)
	if speech {
		cfg := audio.DefaultSpeechConfig()
		s.DetectSpeech(&cfg)
	}
	enc := s.spec.newCodec()
	payload := enc.encode(nil, benchSpeech(s.spec.rate))
	pkt := rtp.Packet{Header: rtp.Header{PayloadType: s.rxPT}, Payload: payload}
	step := s.clock / 50
	var rx rxState
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		pkt.SequenceNumber++
		pkt.Timestamp += step
		s.receive(&rx, &pkt, now)
	}
}

func BenchmarkReceivePCM8k(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecPCMA, sipstage.AudioPCM8k, false)
}
func BenchmarkReceivePCM16k(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecPCMA, sipstage.AudioPCM16k, false)
}
func BenchmarkReceiveG711Passthrough(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecPCMA, sipstage.AudioG711, false)
}
func BenchmarkReceiveAudioNone(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecPCMA, sipstage.AudioNone, false)
}
func BenchmarkReceiveSpeech(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecPCMA, sipstage.AudioPCM8k, true)
}
func BenchmarkReceiveG722PCM16k(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecG722, sipstage.AudioPCM16k, false)
}
func BenchmarkReceiveG722PCM8k(b *testing.B) {
	benchmarkReceive(b, sipstage.CodecG722, sipstage.AudioPCM8k, false)
}

// One uplink frame, from the consumer to an encoded RTP payload.
func benchmarkSend(b *testing.B, codecName string, uplink sipstage.AudioFormat) {
	s := benchSession(b, codecName, sipstage.AudioNone)
	var data []byte
	switch uplink {
	case sipstage.AudioPCM8k:
		data = audio.EncodePCM16LE(nil, benchSpeech(audio.Rate8k))
	case sipstage.AudioPCM16k:
		data = audio.EncodePCM16LE(nil, benchSpeech(audio.Rate16k))
	case sipstage.AudioPCMA:
		spec, _ := lookupCodec(sipstage.CodecPCMA)
		data = spec.newCodec().encode(nil, benchSpeech(audio.Rate8k))
	}
	slot := make([]int16, s.spec.frameSamples())
	var payload []byte
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := s.Send(sipstage.AudioFrame{Format: uplink, Data: data}); err != nil {
			b.Fatal(err)
		}
		t := s.queue.pop(slot)
		payload = s.tx.encode(payload[:0], t.samples)
	}
}

func BenchmarkSend(b *testing.B) {
	benchmarkSend(b, sipstage.CodecPCMA, sipstage.AudioPCM8k)
}
func BenchmarkSendPCM16kToPCMA(b *testing.B) {
	benchmarkSend(b, sipstage.CodecPCMA, sipstage.AudioPCM16k)
}
func BenchmarkSendPCMAUplinkG711(b *testing.B) {
	benchmarkSend(b, sipstage.CodecPCMA, sipstage.AudioPCMA)
}
func BenchmarkSendG722(b *testing.B) {
	benchmarkSend(b, sipstage.CodecG722, sipstage.AudioPCM16k)
}

// One silence slot sent when the uplink queue is empty.
func BenchmarkSendSilencePCMA(b *testing.B) {
	s := benchSession(b, sipstage.CodecPCMA, sipstage.AudioNone)
	out := &rtp.Packet{Header: rtp.Header{PayloadType: s.txPT}}
	slot := make([]int16, s.spec.frameSamples())
	silence := make([]int16, s.spec.frameSamples())
	var silencePayload []byte
	if s.spec.stateless {
		silencePayload = s.tx.encode(nil, silence)
	}
	payloadBuf := make([]byte, 0, len(silence)/s.spec.samplesPerByte)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		t := s.queue.pop(slot)
		switch {
		case t.samples == nil && silencePayload != nil:
			out.Payload = silencePayload
		case t.samples == nil:
			payloadBuf = s.tx.encode(payloadBuf[:0], silence)
			out.Payload = payloadBuf
		default:
			payloadBuf = s.tx.encode(payloadBuf[:0], t.samples)
			out.Payload = payloadBuf
		}
	}
}

// Pure codec microbenchmarks on realistic 20 ms speech frames.
func BenchmarkCodecEncodePCMA(b *testing.B) { benchmarkCodecEncode(b, sipstage.CodecPCMA) }
func BenchmarkCodecDecodePCMA(b *testing.B) { benchmarkCodecDecode(b, sipstage.CodecPCMA) }
func BenchmarkCodecEncodePCMU(b *testing.B) { benchmarkCodecEncode(b, sipstage.CodecPCMU) }
func BenchmarkCodecDecodePCMU(b *testing.B) { benchmarkCodecDecode(b, sipstage.CodecPCMU) }
func BenchmarkCodecEncodeG722(b *testing.B) { benchmarkCodecEncode(b, sipstage.CodecG722) }
func BenchmarkCodecDecodeG722(b *testing.B) { benchmarkCodecDecode(b, sipstage.CodecG722) }

func benchmarkCodecEncode(b *testing.B, name string) {
	spec, _ := lookupCodec(name)
	c := spec.newCodec()
	samples := benchSpeech(spec.rate)
	dst := make([]byte, 0, len(samples)/spec.samplesPerByte)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = c.encode(dst[:0], samples)
	}
}

func benchmarkCodecDecode(b *testing.B, name string) {
	spec, _ := lookupCodec(name)
	enc, dec := spec.newCodec(), spec.newCodec()
	payload := enc.encode(nil, benchSpeech(spec.rate))
	dst := make([]int16, 0, len(payload)*spec.samplesPerByte)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = dec.decode(dst[:0], payload)
	}
}
