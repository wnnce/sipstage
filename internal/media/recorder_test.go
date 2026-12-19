package media

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
)

// blockingWriteSeeker stalls writes after header bytes until gate is closed,
// simulating a slow disk flush.
type blockingWriteSeeker struct {
	io.WriteSeeker
	gate    chan struct{}
	written int
}

func (b *blockingWriteSeeker) Write(p []byte) (int, error) {
	if b.written > 0 {
		<-b.gate
	}
	n, err := b.WriteSeeker.Write(p)
	b.written += n
	return n, err
}

// Even if disk I/O stalls, recorder.sent never blocks the real-time RTP pacer.
func TestRecorderAsyncNonBlockingOnSlowDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slow.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	gate := make(chan struct{})
	bw := &blockingWriteSeeker{WriteSeeker: f, gate: gate}
	rec, err := newRecorder(bw, audio.Rate8k)
	require.NoError(t, err)

	frame := make([]int16, audio.FrameSamples8k)
	// Push 250 frames (> 64 KiB buffer + 50-frame async queue): must return
	// immediately without waiting for gate.
	start := time.Now()
	for range 250 {
		rec.received(buf.Copy(frame))
		rec.sent(frame)
	}
	assert.Less(t, time.Since(start), 500*time.Millisecond, "sent must not block on stalled disk")
	assert.Greater(t, rec.dropped.Load(), uint64(0), "overflow frames are dropped instead of stalling")

	close(gate)
	d, err := rec.stop()
	require.NoError(t, err)
	assert.Greater(t, d, time.Duration(0))
}

func TestRecorderStereoAlignmentAndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stereo.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	rec, err := newRecorder(f, audio.Rate8k)
	require.NoError(t, err)

	left := audio.Tone(440, audio.FrameDuration, audio.Rate8k, 4000)
	right := audio.Tone(880, audio.FrameDuration, audio.Rate8k, 8000)
	for range 5 {
		rec.received(buf.Copy(left))
		rec.sent(right)
	}
	// Concurrent received/sent during stop must not panic or race.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			rec.received(buf.Copy(left))
		}
	})
	wg.Go(func() {
		for range 20 {
			rec.sent(right)
		}
	})
	d, err := rec.stop()
	wg.Wait()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.GreaterOrEqual(t, d, 5*audio.FrameDuration)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	format, samples, err := audio.ReadWAV(bytes.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, audio.WAVFormat{Rate: audio.Rate8k, Channels: 2}, format)
	require.GreaterOrEqual(t, len(samples), 5*2*audio.FrameSamples8k)
	assert.Equal(t, left[3], samples[2*3])
	assert.Equal(t, right[3], samples[2*3+1])
}

type discardWriteSeeker struct{}

func (discardWriteSeeker) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriteSeeker) Seek(int64, int) (int64, error) {
	return 0, nil
}

func BenchmarkRecorderSent(b *testing.B) {
	rec, err := newRecorder(discardWriteSeeker{}, audio.Rate8k)
	require.NoError(b, err)
	defer func() { _, _ = rec.stop() }()

	left := audio.Tone(440, audio.FrameDuration, audio.Rate8k, 4000)
	right := audio.Tone(880, audio.FrameDuration, audio.Rate8k, 8000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rec.received(buf.Copy(left))
		rec.sent(right)
	}
}
