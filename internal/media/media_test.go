package media

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	diagoaudio "github.com/emiago/diago/audio"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// sbcOffer mirrors the SDP a typical carrier SBC sends.
func sbcOffer(port int) []byte {
	return fmt.Appendf(nil, strings.ReplaceAll(`v=0
o=- 1 1 IN IP4 127.0.0.1
s=-
c=IN IP4 127.0.0.1
t=0 0
m=audio %d RTP/AVP 8 0 18 9 101
a=rtpmap:8 PCMA/8000
a=rtpmap:0 PCMU/8000
a=rtpmap:18 G729/8000
a=rtpmap:9 G722/8000
a=rtpmap:101 telephone-event/8000
a=fmtp:101 0-16
a=rtcp:%d
a=rtcp-mux
a=ptime:20
a=sendrecv
`, "\n", "\r\n"), port, port+1)
}

// recorded collects what the media reports.
type recorded struct {
	mu     sync.Mutex
	frames []sipstage.AudioFrame
	events []sipstage.Event
}

func (r *recorded) onFrame(f sipstage.AudioFrame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, f)
}

func (r *recorded) onEvent(e sipstage.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorded) snapshot() ([]sipstage.AudioFrame, []sipstage.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sipstage.AudioFrame(nil), r.frames...), append([]sipstage.Event(nil), r.events...)
}

func (r *recorded) find(kind string) []sipstage.Event {
	_, events := r.snapshot()
	var out []sipstage.Event
	for _, e := range events {
		if e.Kind() == kind {
			out = append(out, e)
		}
	}
	return out
}

type fixture struct {
	media *Session
	peer  *net.UDPConn
	rec   *recorded
	epoch time.Time
}

func newFixture(t *testing.T, downlink sipstage.AudioFormat) *fixture {
	t.Helper()
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })

	rec := &recorded{}
	epoch := time.Now()
	m, err := f.NewMedia(t.Context(), port.MediaOptions{
		Epoch:         epoch,
		Downlink:      downlink,
		Timeout:       300 * time.Millisecond,
		StatsInterval: 100 * time.Millisecond,
		OnFrame:       rec.onFrame,
		OnEvent:       rec.onEvent,
	})
	require.NoError(t, err)
	s := m.(*Session)
	t.Cleanup(s.Close)

	answer, err := s.Answer(sbcOffer(peer.LocalAddr().(*net.UDPAddr).Port))
	require.NoError(t, err)
	assert.Contains(t, string(answer), "RTP/AVP 8 101", "answers with the preferred codec only")
	assert.Equal(t, "PCMA", s.Codec())
	return &fixture{media: s, peer: peer, rec: rec, epoch: epoch}
}

// sendFrames sends n PCMA frames of samples from the peer at 20 ms intervals.
func (fx *fixture) sendFrames(t *testing.T, samples []int16, n int, seq uint16) {
	t.Helper()
	g := pcma()
	to := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fx.media.ms.Laddr.Port}
	for i := range n {
		pkt := rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: seq + uint16(i), Timestamp: uint32(i * 160), SSRC: 1},
			Payload: g.encode(nil, samples),
		}
		raw, err := pkt.Marshal()
		require.NoError(t, err)
		_, err = fx.peer.WriteToUDP(raw, to)
		require.NoError(t, err)
		time.Sleep(audio.FrameDuration)
	}
}

// receive reads packets sent by the media until timeout.
func (fx *fixture) receive(t *testing.T, timeout time.Duration) []rtp.Packet {
	t.Helper()
	var pkts []rtp.Packet
	buf := make([]byte, 1500)
	deadline := time.Now().Add(timeout)
	for {
		require.NoError(t, fx.peer.SetReadDeadline(deadline))
		n, err := fx.peer.Read(buf)
		if err != nil {
			return pkts
		}
		var p rtp.Packet
		require.NoError(t, p.Unmarshal(append([]byte(nil), buf[:n]...)))
		pkts = append(pkts, p)
	}
}

func TestReceiveDeliversTimestampedFrames(t *testing.T) {
	fx := newFixture(t, sipstage.AudioPCM8k)
	fx.media.DetectSpeech(&audio.SpeechConfig{ThresholdDBFS: -45, MinSpeech: 40 * time.Millisecond, MinSilence: 100 * time.Millisecond})
	fx.media.Start()

	tone := audio.Tone(440, audio.FrameDuration, audio.Rate8k, 8000)
	fx.sendFrames(t, tone, 10, 100)
	fx.sendFrames(t, make([]int16, audio.FrameSamples8k), 10, 110)

	require.Eventually(t, func() bool { return len(fx.rec.find(sipstage.KindMediaSpeechStop)) == 1 }, 2*time.Second, 10*time.Millisecond)
	frames, _ := fx.rec.snapshot()
	require.Len(t, frames, 20)
	assert.Equal(t, sipstage.AudioPCM8k, frames[0].Format)
	assert.Len(t, frames[0].Data, 2*audio.FrameSamples8k)
	assert.Equal(t, uint16(100), frames[0].Seq)
	for i := 1; i < len(frames); i++ {
		assert.Greater(t, frames[i].At, frames[i-1].At, "arrival times increase")
	}
	got := audio.DecodePCM16LE(nil, frames[0].Data)
	assert.InDelta(t, audio.DBFS(tone), audio.DBFS(got), 0.5, "PCMA round trip keeps the level")

	first := fx.rec.find(sipstage.KindMediaFirstRx)
	require.Len(t, first, 1)
	assert.Equal(t, frames[0].At, first[0].Header().At)
	starts := fx.rec.find(sipstage.KindMediaSpeechStart)
	require.Len(t, starts, 1)
	assert.Equal(t, frames[0].At, starts[0].Header().At, "speech starts at the first loud frame")
}

func TestReceiveDetectsLossAndReorder(t *testing.T) {
	fx := newFixture(t, sipstage.AudioG711)
	fx.media.Start()
	silence := make([]int16, audio.FrameSamples8k)
	for _, seq := range []uint16{1, 2, 5, 3, 5, 6} {
		fx.sendFrames(t, silence, 1, seq)
	}
	require.Eventually(t, func() bool { return fx.media.Stats().RxPackets == 6 }, time.Second, 10*time.Millisecond)

	stats := fx.media.Stats()
	assert.Equal(t, uint64(2), stats.RxLost)
	assert.Equal(t, uint64(1), stats.RxReordered)
	assert.Equal(t, uint64(1), stats.RxDuplicates)
	frames, _ := fx.rec.snapshot()
	require.Len(t, frames, 4)
	assert.Equal(t, sipstage.AudioPCMA, frames[0].Format)
	assert.Len(t, frames[0].Data, audio.FrameSamples8k)
	assert.Equal(t, sipstage.FlagGap, frames[2].Flags&sipstage.FlagGap, "frame after the gap is flagged")
}

func TestSendPacesQueuedAudioAndMarks(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	tone := audio.Tone(440, 100*time.Millisecond, audio.Rate8k, 8000)
	require.NoError(t, fx.media.Send(sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: audio.EncodePCM16LE(nil, tone)}))
	fx.media.Mark("prompt-end")
	fx.media.Start()

	pkts := fx.receive(t, 400*time.Millisecond)
	require.GreaterOrEqual(t, len(pkts), 15)
	assert.True(t, pkts[0].Marker)
	for i := 1; i < len(pkts); i++ {
		assert.Equal(t, pkts[i-1].SequenceNumber+1, pkts[i].SequenceNumber)
		assert.Equal(t, pkts[i-1].Timestamp+160, pkts[i].Timestamp)
	}
	g := pcma()
	assert.Greater(t, audio.DBFS(g.decode(pkts[0].Payload).Data()), -30.0, "queued tone is sent first")
	assert.Less(t, audio.DBFS(g.decode(pkts[10].Payload).Data()), -60.0, "silence after the queue drains")

	marks := fx.rec.find(sipstage.KindMediaMark)
	require.Len(t, marks, 1)
	assert.Equal(t, "prompt-end", marks[0].(*sipstage.MediaMark).Name)
	assert.InDelta(t, float64(100*time.Millisecond), float64(marks[0].Header().At-fx.rec.find(sipstage.KindMediaFirstTx)[0].Header().At), float64(30*time.Millisecond),
		"the mark fires when the 100 ms of audio before it has been sent")
	assert.Len(t, fx.rec.find(sipstage.KindMediaUnderrun), 1)
	assert.NotEmpty(t, fx.rec.find(sipstage.KindMediaStats))
	assert.NotEmpty(t, fx.rec.find(sipstage.KindMediaTimeout), "no RTP was received")
}

func TestClearDropsQueuedAudio(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	long := audio.Tone(440, time.Second, audio.Rate8k, 8000)
	fx.media.Play("asset-1", port.Clip{Samples: long, Rate: audio.Rate8k}, false)
	fx.media.Clear()
	fx.media.Start()
	pkts := fx.receive(t, 100*time.Millisecond)
	require.NotEmpty(t, pkts)
	assert.Less(t, audio.DBFS(pcma().decode(pkts[0].Payload).Data()), -60.0)
	assert.Empty(t, fx.rec.find(sipstage.KindMediaPlayDone))
}

func TestPlayReportsDone(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	fx.media.Play("beep", port.Clip{Samples: audio.Tone(1000, 60*time.Millisecond, audio.Rate8k, 8000), Rate: audio.Rate8k}, false)
	fx.media.Start()
	require.Eventually(t, func() bool { return len(fx.rec.find(sipstage.KindMediaPlayDone)) == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, "beep", fx.rec.find(sipstage.KindMediaPlayDone)[0].(*sipstage.MediaPlayDone).AssetID)
}

func TestRecordingWritesStereoWAV(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	path := filepath.Join(t.TempDir(), "rec.wav")
	file, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, fx.media.StartRecording(file))
	require.Error(t, fx.media.StartRecording(file), "only one recording at a time")
	fx.media.Start()

	fx.sendFrames(t, audio.Tone(440, audio.FrameDuration, audio.Rate8k, 8000), 10, 1)
	d, err := fx.media.StopRecording()
	require.NoError(t, err)
	require.NoError(t, file.Close())
	assert.GreaterOrEqual(t, d, 150*time.Millisecond)

	raw, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	format, samples, err := audio.ReadWAV(raw)
	require.NoError(t, err)
	assert.Equal(t, audio.WAVFormat{Rate: audio.Rate8k, Channels: 2}, format)
	left := make([]int16, 0, len(samples)/2)
	for i := 0; i < len(samples); i += 2 {
		left = append(left, samples[i])
	}
	assert.Greater(t, audio.DBFS(left), -40.0, "the received tone is on the left channel")
}

func TestUplinkFormats(t *testing.T) {
	tone := audio.Tone(440, audio.FrameDuration, audio.Rate8k, 8000)
	cases := map[sipstage.AudioFormat][]byte{
		sipstage.AudioPCM8k:  audio.EncodePCM16LE(nil, tone),
		sipstage.AudioPCM16k: audio.EncodePCM16LE(nil, audio.Upsample2x(nil, tone)),
		sipstage.AudioPCMA:   pcma().encode(nil, tone),
	}
	for format, data := range cases {
		var r txResampler
		samples, err := r.toSamples(sipstage.AudioFrame{Format: format, Data: data}, audio.Rate8k)
		require.NoError(t, err, format)
		assert.Equal(t, audio.FrameSamples8k, samples.Len(), format)
		assert.InDelta(t, audio.DBFS(tone), audio.DBFS(samples.Data()), 0.5, format)
		samples.Release()
	}
	var r txResampler
	_, err := r.toSamples(sipstage.AudioFrame{Format: "opus"}, audio.Rate8k)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestSendAfterCloseFails(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	fx.media.Start()
	fx.media.Close()
	fx.media.Close() // idempotent
	assert.ErrorIs(t, fx.media.Send(sipstage.AudioFrame{Format: sipstage.AudioPCM8k}), sipstage.ErrCallEnded)
}

func TestQueueMarksAndLoop(t *testing.T) {
	var q txQueue
	q.pushMark("start")
	q.pushAsset("loop", []int16{1, 2, 3}, true)
	tk := q.pop(make([]int16, 8))
	assert.Equal(t, []string{"start"}, tk.marks)
	assert.Equal(t, []int16{1, 2, 3, 1, 2, 3, 1, 2}, tk.samples)
	assert.Empty(t, tk.played)
	q.clear()
	tk = q.pop(make([]int16, 8))
	assert.Nil(t, tk.samples)
	assert.True(t, tk.underrun)
	assert.False(t, q.pop(make([]int16, 8)).underrun, "underrun is reported once")
}

func TestConfigValidate(t *testing.T) {
	require.NoError(t, Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 20000, PortMax: 20010}.Validate())
	assert.Error(t, DefaultConfig().Validate(), "unspecified bind needs a public IP")
	assert.Error(t, Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 10, PortMax: 20}.Validate())
}

func TestOfferAndAccept(t *testing.T) {
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	caller, err := f.NewMedia(t.Context(), port.MediaOptions{Epoch: time.Now(), Timeout: time.Second, StatsInterval: time.Second})
	require.NoError(t, err)
	t.Cleanup(caller.Close)
	callee, err := f.NewMedia(t.Context(), port.MediaOptions{Epoch: time.Now(), Timeout: time.Second, StatsInterval: time.Second})
	require.NoError(t, err)
	t.Cleanup(callee.Close)

	offer, err := caller.Offer()
	require.NoError(t, err)
	assert.Contains(t, string(offer), "RTP/AVP 8 0 101", "offers PCMA, PCMU and DTMF")
	answer, err := callee.Answer(offer)
	require.NoError(t, err)
	require.NoError(t, caller.Accept(answer))
	assert.Equal(t, "PCMA", caller.Codec())
	assert.Equal(t, callee.LocalAddr(), caller.RemoteAddr())

	caller.Start()
	callee.Start()
	require.Eventually(t, func() bool {
		return caller.Stats().RxPackets > 5 && callee.Stats().RxPackets > 5
	}, 2*time.Second, 10*time.Millisecond, "RTP flows both ways")
	assert.Error(t, caller.Accept([]byte("not sdp")))
}

func TestOnePortRangePerProcess(t *testing.T) {
	cfg := Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}
	_, err := NewFactory(cfg, slog.New(slog.DiscardHandler))
	require.NoError(t, err, "the range of the other tests")
	_, err = NewFactory(cfg, slog.New(slog.DiscardHandler))
	require.NoError(t, err, "the same range again")
	cfg.PortMax = 40500
	_, err = NewFactory(cfg, slog.New(slog.DiscardHandler))
	assert.ErrorContains(t, err, "one range per process")
}

// pcmaCodec encodes and decodes like the PCMA of a call.
type pcmaCodec struct{ codec }

func pcma() pcmaCodec {
	spec, _ := lookupCodec(sipstage.CodecPCMA)
	return pcmaCodec{spec.newCodec()}
}

// decode returns the samples of payload in a pooled buffer.
func (p pcmaCodec) decode(payload []byte) *buf.Buffer[int16] {
	return buf.Copy(p.codec.decode(nil, payload))
}

// The tables give what diago's codecs give for every possible 8-bit code and
// every possible 16-bit PCM sample.
func TestG711TablesMatchDiago(t *testing.T) {
	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(i)
	}
	allSamples := make([]int16, 1<<16)
	for i := range allSamples {
		allSamples[i] = int16(i)
	}
	allPCM := audio.EncodePCM16LE(nil, allSamples)

	for _, name := range []string{sipstage.CodecPCMA, sipstage.CodecPCMU} {
		spec, _ := lookupCodec(name)
		g := spec.newCodec()
		want := make([]byte, 512)
		if spec.name == sipstage.CodecPCMU {
			_, _ = diagoaudio.DecodeUlawTo(want, payload)
		} else {
			_, _ = diagoaudio.DecodeAlawTo(want, payload)
		}
		got := g.decode(nil, payload)
		assert.Equal(t, audio.DecodePCM16LE(nil, want), got, spec.name)

		wantEnc := make([]byte, len(allSamples))
		if spec.name == sipstage.CodecPCMU {
			_, _ = diagoaudio.EncodeUlawTo(wantEnc, allPCM)
		} else {
			_, _ = diagoaudio.EncodeAlawTo(wantEnc, allPCM)
		}
		assert.Equal(t, wantEnc, g.encode(nil, allSamples), spec.name)
	}
}

// Uplink audio is released once it has been sent, or cleared.
func TestQueueReleasesUplinkAudio(t *testing.T) {
	var q txQueue
	sent, cleared := buf.Copy([]int16{1, 2, 3}), buf.Copy([]int16{4})
	keepSent, keepCleared := sent.Retain(), cleared.Retain() // watch them
	q.pushAudio(sent)
	tk := q.pop(make([]int16, 8))
	assert.Equal(t, []int16{1, 2, 3, 0, 0, 0, 0, 0}, tk.samples)
	assert.False(t, keepSent.Shared(), "the queue let go once sent")
	q.pushAudio(cleared)
	q.clear()
	assert.False(t, keepCleared.Shared(), "and when cleared")
	keepSent.Release()
	keepCleared.Release()
}

// Clips and uplink audio are converted to the call's sample rate.
func TestSampleRateConversion(t *testing.T) {
	tone8k := audio.Tone(440, audio.FrameDuration, audio.Rate8k, 8000)
	tone16k := audio.Tone(440, audio.FrameDuration, audio.Rate16k, 8000)
	assert.Len(t, clipAt(port.Clip{Samples: tone16k, Rate: audio.Rate16k}, audio.Rate8k), len(tone8k))
	assert.Len(t, clipAt(port.Clip{Samples: tone8k, Rate: audio.Rate8k}, audio.Rate16k), len(tone16k))
	assert.Equal(t, tone8k, clipAt(port.Clip{Samples: tone8k, Rate: audio.Rate8k}, audio.Rate8k), "same rate is not copied")

	var r txResampler
	b, err := r.toSamples(sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: audio.EncodePCM16LE(nil, tone8k)}, audio.Rate16k)
	require.NoError(t, err)
	assert.Equal(t, len(tone16k), b.Len())
	b.Release()
}

func TestAnswerFollowsThePreference(t *testing.T) {
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	for prefs, want := range map[string]string{
		"G722,PCMA": "RTP/AVP 9 101",
		"PCMU,G722": "RTP/AVP 0 101",
		"":          "RTP/AVP 8 101",
	} {
		var codecs []string
		if prefs != "" {
			codecs = strings.Split(prefs, ",")
		}
		m, err := f.NewMedia(t.Context(), port.MediaOptions{Epoch: time.Now(), Codecs: codecs})
		require.NoError(t, err)
		answer, err := m.Answer(sbcOffer(30000))
		require.NoError(t, err, prefs)
		assert.Contains(t, string(answer), want, prefs)
		m.Close()
	}
	m, err := f.NewMedia(t.Context(), port.MediaOptions{Epoch: time.Now(), Codecs: []string{sipstage.CodecG722}})
	require.NoError(t, err)
	defer m.Close()
	_, err = m.Answer(bytes.ReplaceAll(sbcOffer(30000), []byte(" 9 101"), []byte(" 101")))
	assert.ErrorContains(t, err, "none of the codecs")
}

// A G.722 call carries 16 kHz audio: 320 samples per frame in 160 payload
// bytes, with the RTP clock at 8000 Hz.
func TestG722Call(t *testing.T) {
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	rec := &recorded{}
	opts := port.MediaOptions{Epoch: time.Now(), Timeout: time.Second, StatsInterval: time.Second, Codecs: []string{sipstage.CodecG722}}
	caller, err := f.NewMedia(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(caller.Close)
	opts.Downlink, opts.OnFrame = sipstage.AudioPCM16k, rec.onFrame
	callee, err := f.NewMedia(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(callee.Close)

	offer, err := caller.Offer()
	require.NoError(t, err)
	answer, err := callee.Answer(offer)
	require.NoError(t, err)
	require.NoError(t, caller.Accept(answer))
	assert.Equal(t, sipstage.CodecG722, caller.Codec())
	assert.Equal(t, sipstage.CodecG722, callee.Codec())

	tone := audio.Tone(5000, 400*time.Millisecond, audio.Rate16k, 8000) // above the narrowband limit
	require.NoError(t, caller.Send(sipstage.AudioFrame{Format: sipstage.AudioPCM16k, Data: audio.EncodePCM16LE(nil, tone)}))
	caller.Start()
	callee.Start()
	require.Eventually(t, func() bool { frames, _ := rec.snapshot(); return len(frames) >= 15 }, 2*time.Second, 10*time.Millisecond)
	frames, _ := rec.snapshot()
	assert.Len(t, frames[0].Data, 2*audio.SamplesPerFrame(audio.Rate16k))
	assert.Equal(t, frames[0].RTPTimestamp+160, frames[1].RTPTimestamp, "the RTP clock runs at 8000 Hz")
	assert.Greater(t, audio.DBFS(audio.DecodePCM16LE(nil, frames[10].Data)), -20.0, "a 5 kHz tone survives")
}

// After early media the answer of the 200 may repeat the SDP or omit it,
// but not change the media.
func TestAcceptAfterEarlyMedia(t *testing.T) {
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	caller, err := f.NewMedia(t.Context(), port.MediaOptions{Epoch: time.Now()})
	require.NoError(t, err)
	t.Cleanup(caller.Close)
	_, err = caller.Offer()
	require.NoError(t, err)
	early := sbcOffer(30000) // as the callee's answer
	require.NoError(t, caller.Accept(early))
	require.NoError(t, caller.Accept(early), "the same SDP again")
	require.NoError(t, caller.Accept(nil), "no SDP in the 200")
	err = caller.Accept(sbcOffer(30010))
	assert.ErrorIs(t, err, ErrReofferUnsupported)
	assert.ErrorContains(t, err, "media address changed")
}
