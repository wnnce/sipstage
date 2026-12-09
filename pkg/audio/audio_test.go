package audio

import (
	"bytes"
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
