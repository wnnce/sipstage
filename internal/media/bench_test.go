package media

import (
	"context"
	"testing"
	"time"

	"github.com/emiago/diago/media"
	"github.com/pion/rtp"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// benchSession is a media session without sockets, for the receive and send
// paths.
func benchSession(b *testing.B, downlink sipstage.AudioFormat) *Session {
	b.Helper()
	spec, _ := lookupCodec(sipstage.CodecPCMA)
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
func benchmarkReceive(b *testing.B, downlink sipstage.AudioFormat, speech bool) {
	s := benchSession(b, downlink)
	if speech {
		cfg := audio.DefaultSpeechConfig()
		s.DetectSpeech(&cfg)
	}
	pkt := rtp.Packet{Header: rtp.Header{PayloadType: s.rxPT}, Payload: make([]byte, audio.FrameSamples8k)}
	var rx rxState
	now := time.Now()
	b.ReportAllocs()
	for range b.N {
		pkt.SequenceNumber++
		pkt.Timestamp += audio.FrameSamples8k
		s.receive(&rx, &pkt, now)
	}
}

func BenchmarkReceivePCM8k(b *testing.B)  { benchmarkReceive(b, sipstage.AudioPCM8k, false) }
func BenchmarkReceivePCM16k(b *testing.B) { benchmarkReceive(b, sipstage.AudioPCM16k, false) }
func BenchmarkReceiveSpeech(b *testing.B) { benchmarkReceive(b, sipstage.AudioPCM8k, true) }

// One uplink frame, from the consumer to an encoded RTP payload.
func BenchmarkSend(b *testing.B) {
	s := benchSession(b, sipstage.AudioPCM8k)
	pcm := make([]byte, 2*audio.FrameSamples8k)
	slot := make([]int16, audio.FrameSamples8k)
	var payload []byte
	b.ReportAllocs()
	for range b.N {
		if err := s.Send(sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: pcm}); err != nil {
			b.Fatal(err)
		}
		t := s.queue.pop(slot)
		payload = s.tx.encode(payload[:0], t.samples)
	}
}
