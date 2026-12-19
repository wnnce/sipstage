package audio

import (
	"bytes"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sine(amplitude int16) []int16 {
	return Tone(440, FrameDuration, Rate8k, amplitude)
}

func TestDBFS(t *testing.T) {
	assert.Equal(t, SilenceDBFS, DBFS(nil))
	assert.Equal(t, SilenceDBFS, DBFS(make([]int16, FrameSamples8k)))
	// A full-scale sine has an RMS of -3.01 dBFS.
	assert.InDelta(t, -3.01, DBFS(sine(32767)), 0.1)
	// All -32768 exercises the int32 sign-bit boundary of VPMADDWD (2^31) and
	// tail handling (non-multiple of 16).
	minScale := make([]int16, 37)
	for i := range minScale {
		minScale[i] = -32768
	}
	assert.InDelta(t, 0.0, DBFS(minScale), 1e-6)
}

func TestPCM16LERoundTrip(t *testing.T) {
	in := []int16{0, 1, -1, 32767, -32768, 1234}
	b := EncodePCM16LE(nil, in)
	require.Len(t, b, 2*len(in))
	assert.Equal(t, in, DecodePCM16LE(nil, b))
	assert.Len(t, DecodePCM16LE(nil, b[:3]), 1, "trailing odd byte is ignored")
}

func feed(d *SpeechDetector, frames [][]int16) []SpeechEdge {
	var edges []SpeechEdge
	for i, f := range frames {
		if e, ok := d.Feed(f, time.Duration(i)*FrameDuration, FrameDuration); ok {
			edges = append(edges, e)
		}
	}
	return edges
}

// Comfort noise on real calls sits at about -72 dBFS and must not count as
// speech.
func TestSpeechIgnoresNearSilence(t *testing.T) {
	noise := make([]int16, FrameSamples8k)
	for i := range noise {
		noise[i] = int16(8 * (1 - 2*(i%2)))
	}
	require.InDelta(t, -72, DBFS(noise), 2)

	frames := make([][]int16, 500)
	for i := range frames {
		frames[i] = noise
	}
	assert.Empty(t, feed(NewSpeechDetector(DefaultSpeechConfig()), frames))
}

func TestSpeechEdgesAreStampedAtRunStart(t *testing.T) {
	silence := make([]int16, FrameSamples8k)
	speech := sine(3000) // about -24 dBFS
	frames := make([][]int16, 0, 100)
	for i := range 100 {
		switch {
		case i >= 10 && i < 40 && i != 12: // one dip at 12 resets the start run
			frames = append(frames, speech)
		case i >= 40 && i < 45: // a 100 ms gap is shorter than MinSilence
			frames = append(frames, silence)
		case i >= 45 && i < 60:
			frames = append(frames, speech)
		default:
			frames = append(frames, silence)
		}
	}

	edges := feed(NewSpeechDetector(DefaultSpeechConfig()), frames)
	require.Len(t, edges, 2)
	assert.True(t, edges[0].Start)
	assert.Equal(t, 13*FrameDuration, edges[0].At)
	assert.False(t, edges[1].Start)
	assert.Equal(t, 60*FrameDuration, edges[1].At)
}

func TestSpeechConfigValidate(t *testing.T) {
	require.NoError(t, DefaultSpeechConfig().Validate())
	assert.Error(t, SpeechConfig{ThresholdDBFS: 0}.Validate())
	assert.Error(t, SpeechConfig{ThresholdDBFS: -40, MinSpeech: -time.Second}.Validate())
}

func TestResampleRoundTrip(t *testing.T) {
	src := Tone(300, 100*time.Millisecond, Rate8k, 8000)
	up := Upsample2x(nil, src)
	require.Len(t, up, 2*len(src))
	down := Downsample2x(nil, up)
	require.Len(t, down, len(src))
	assert.InDelta(t, DBFS(src), DBFS(down), 0.5)

	// DC unity gain on constant signals.
	dc := make([]int16, FrameSamples8k)
	for i := range dc {
		dc[i] = 10000
	}
	assert.Equal(t, dc, Downsample2x(nil, Upsample2x(nil, dc)))
}

func TestUpsampler2xStreamingAndFused(t *testing.T) {
	src := Tone(1000, 100*time.Millisecond, Rate8k, 12000)

	var whole Upsampler2x
	want := whole.Process(nil, src)
	require.Len(t, want, 2*len(src))

	// Frame-by-frame streaming must be bit-exact with processing all at once.
	var stream, fusedLE, fromLE Upsampler2x
	var got, gotFromLE []int16
	var gotLE []byte
	for off := 0; off < len(src); off += FrameSamples8k {
		chunk := src[off : off+FrameSamples8k]
		got = stream.Process(got, chunk)
		gotLE = fusedLE.ProcessPCM16LE(gotLE, chunk)
		gotFromLE = fromLE.ProcessFromPCM16LE(gotFromLE, EncodePCM16LE(nil, chunk))
	}
	assert.Equal(t, want, got, "streaming matches whole")
	assert.Equal(t, EncodePCM16LE(nil, want), gotLE, "fused ProcessPCM16LE is bit-exact")
	assert.Equal(t, want, gotFromLE, "fused ProcessFromPCM16LE is bit-exact")

	stream.Reset()
	assert.Equal(t, want[:2*FrameSamples8k], stream.Process(nil, src[:FrameSamples8k]), "reset restores zero state")
}

func TestDownsampler2xStreamingAndFused(t *testing.T) {
	src := Tone(1000, 100*time.Millisecond, Rate16k, 12000)
	frame16k := SamplesPerFrame(Rate16k)

	var whole Downsampler2x
	want := whole.Process(nil, src)
	require.Len(t, want, len(src)/2)

	var stream, fusedLE, fromLE Downsampler2x
	var got, gotFromLE []int16
	var gotLE []byte
	for off := 0; off < len(src); off += frame16k {
		chunk := src[off : off+frame16k]
		got = stream.Process(got, chunk)
		gotLE = fusedLE.ProcessPCM16LE(gotLE, chunk)
		gotFromLE = fromLE.ProcessFromPCM16LE(gotFromLE, EncodePCM16LE(nil, chunk))
	}
	assert.Equal(t, want, got, "streaming matches whole")
	assert.Equal(t, EncodePCM16LE(nil, want), gotLE, "fused ProcessPCM16LE is bit-exact")
	assert.Equal(t, want, gotFromLE, "fused ProcessFromPCM16LE is bit-exact")

	stream.Reset()
	assert.Equal(t, want[:FrameSamples8k], stream.Process(nil, src[:frame16k]), "reset restores zero state")
}

func TestDownsample2xAntiAliasing(t *testing.T) {
	// Passband tone (1 kHz) survives with < 0.2 dB loss.
	pass := Tone(1000, 100*time.Millisecond, Rate16k, 16000)
	assert.InDelta(t, DBFS(pass), DBFS(Downsample2x(nil, pass)), 0.2)

	// Stopband tone (6 kHz, above the 4 kHz Nyquist limit) is suppressed by > 45 dB.
	stop := Tone(6000, 100*time.Millisecond, Rate16k, 16000)
	var ds Downsampler2x
	out := ds.Process(nil, stop)
	// Skip the 16-sample filter startup transient when measuring steady-state attenuation.
	assert.Less(t, DBFS(out[16:])-DBFS(stop), -45.0, "6 kHz stopband should be strongly attenuated")
}

func TestWAVRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	w, err := NewWAVWriter(f, WAVFormat{Rate: Rate8k, Channels: 2})
	require.NoError(t, err)
	samples := []int16{1, -1, 2, -2, 3, -3}
	require.NoError(t, w.Write(samples))
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	assert.InDelta(t, 3.0/Rate8k, w.Duration(), 1e-9)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	format, got, err := ReadWAV(bytes.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, WAVFormat{Rate: Rate8k, Channels: 2}, format)
	assert.Equal(t, samples, got)
}

type countingWriteSeeker struct {
	io.WriteSeeker
	writes int
}

func (c *countingWriteSeeker) Write(p []byte) (int, error) {
	c.writes++
	return c.WriteSeeker.Write(p)
}

// WAVWriter buffers small 20 ms frames into 64 KiB chunks so disk write
// syscalls are orders of magnitude fewer than frame writes.
func TestWAVWriterBufferedAndStereo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "buffered.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	cw := &countingWriteSeeker{WriteSeeker: f}

	w, err := NewWAVWriter(cw, WAVFormat{Rate: Rate8k, Channels: 2})
	require.NoError(t, err)
	left := Tone(440, FrameDuration, Rate8k, 4000)
	right := Tone(880, FrameDuration, Rate8k, 8000)
	// 200 frames * 640 B = 128 KiB (> 2x buffer size).
	for range 200 {
		require.NoError(t, w.WriteStereo(left, right))
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	// 1 initial header + ~2 buffered flushes + 1 final header rewrite << 200.
	assert.Less(t, cw.writes, 10, "small frames must be coalesced by bufio.Writer")

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	format, samples, err := ReadWAV(bytes.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, WAVFormat{Rate: Rate8k, Channels: 2}, format)
	require.Len(t, samples, 200*2*FrameSamples8k)
	assert.Equal(t, left[5], samples[2*5], "left channel preserved")
	assert.Equal(t, right[5], samples[2*5+1], "right channel preserved")
}

func TestReadWAVRejectsGarbage(t *testing.T) {
	_, _, err := ReadWAV(bytes.NewReader([]byte("not a wav file at all")))
	assert.ErrorIs(t, err, ErrNotWAV)
}

func TestTone(t *testing.T) {
	tone := Tone(1000, time.Second, Rate8k, 1000)
	require.Len(t, tone, Rate8k)
	assert.InDelta(t, 20*math.Log10(1000/math.Sqrt2/32768), DBFS(tone), 0.1)
}

// Speaking changes only when an edge is reported: after MinSpeech of speech
// and MinSilence of silence, not on the first frame of either.
func TestSpeakingFollowsEdges(t *testing.T) {
	d := NewSpeechDetector(DefaultSpeechConfig())
	silence, speech := make([]int16, FrameSamples8k), sine(3000)
	at := time.Duration(0)
	step := func(frame []int16) bool {
		_, edge := d.Feed(frame, at, FrameDuration)
		at += FrameDuration
		return edge
	}
	// untilEdge feeds frame until an edge, at most one second of it.
	untilEdge := func(frame []int16) {
		for range 50 {
			if step(frame) {
				return
			}
		}
		t.Fatal("no edge within one second")
	}

	assert.False(t, d.Speaking())
	assert.False(t, step(speech))
	assert.False(t, d.Speaking(), "one frame is shorter than MinSpeech")
	untilEdge(speech)
	assert.True(t, d.Speaking())
	assert.Equal(t, DefaultSpeechConfig().MinSpeech, at)

	assert.False(t, step(silence))
	assert.True(t, d.Speaking(), "one frame is shorter than MinSilence")
	untilEdge(silence)
	assert.False(t, d.Speaking())
}
