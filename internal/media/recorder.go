package media

import (
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
)

const (
	// maxRecorderBacklog bounds received frames waiting for the next send slot.
	maxRecorderBacklog = 25
	// recorderQueueSize bounds interleaved stereo frames waiting for the async
	// disk writer (50 frames = 1 s of 20 ms audio).
	recorderQueueSize = 50
)

// recorder writes a stereo WAV at the call's sample rate: left is the remote
// party (received), right is the platform (sent). It is clocked by the send
// pacer: every slot pairs the sent frame with the oldest received frame (or
// silence), interleaves them into a pooled byte buffer, and hands it off
// without blocking to a dedicated writer goroutine so disk I/O never stalls
// the real-time RTP pacer or receiver.
type recorder struct {
	mu     sync.Mutex
	closed bool
	rx     [maxRecorderBacklog]*buf.Buffer[int16]
	rxHead int
	rxLen  int
	ch     chan *buf.Buffer[byte]

	// Owned exclusively by writeLoop until wg.Wait completes in stop.
	wav    *audio.WAVWriter
	frames int
	err    error
	wg     sync.WaitGroup

	dropped atomic.Uint64
}

func newRecorder(w io.WriteSeeker, rate int) (*recorder, error) {
	wav, err := audio.NewWAVWriter(w, audio.WAVFormat{Rate: rate, Channels: 2})
	if err != nil {
		return nil, err
	}
	r := &recorder{
		wav: wav,
		ch:  make(chan *buf.Buffer[byte], recorderQueueSize),
	}
	r.wg.Go(r.writeLoop)
	return r, nil
}

// received queues one frame from the remote party, taking over samples's
// reference until the next sent slot pairs it (or stop discards it).
func (r *recorder) received(samples *buf.Buffer[int16]) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		samples.Release()
		return
	}
	if r.rxLen == maxRecorderBacklog {
		old := r.rx[r.rxHead]
		r.rx[r.rxHead] = samples
		r.rxHead = (r.rxHead + 1) % maxRecorderBacklog
		r.mu.Unlock()
		old.Release()
		return
	}
	tail := (r.rxHead + r.rxLen) % maxRecorderBacklog
	r.rx[tail] = samples
	r.rxLen++
	r.mu.Unlock()
}

// sent pairs samples with the oldest received frame, interleaves them into a
// pooled PCM16LE buffer, and enqueues it for async disk writing without ever
// blocking the send pacer.
func (r *recorder) sent(samples []int16) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	var remoteBuf *buf.Buffer[int16]
	if r.rxLen > 0 {
		remoteBuf = r.rx[r.rxHead]
		r.rx[r.rxHead] = nil
		r.rxHead = (r.rxHead + 1) % maxRecorderBacklog
		r.rxLen--
	}
	r.mu.Unlock()

	var remote []int16
	if remoteBuf != nil {
		remote = remoteBuf.Data()
	}
	pcm := buf.Get[byte](4 * len(samples))
	pcm.Resize(len(audio.EncodeStereoPCM16LE(pcm.Data()[:0], remote, samples)))
	if remoteBuf != nil {
		remoteBuf.Release()
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		pcm.Release()
		return
	}
	select {
	case r.ch <- pcm:
		r.mu.Unlock()
		return
	default:
	}
	// Disk writer fell behind: drop the oldest queued frame so RTP pacing
	// never blocks.
	var dropped *buf.Buffer[byte]
	select {
	case dropped = <-r.ch:
		r.dropped.Add(1)
	default:
	}
	select {
	case r.ch <- pcm:
	default:
		r.dropped.Add(1)
		dropped, pcm = pcm, dropped
	}
	r.mu.Unlock()
	if dropped != nil {
		dropped.Release()
	}
}

func (r *recorder) writeLoop() {
	for pcm := range r.ch {
		if r.err == nil {
			if err := r.wav.WriteRaw(pcm.Data()); err != nil {
				r.err = err
			} else {
				r.frames++
			}
		}
		pcm.Release()
	}
}

// stop closes the queue, waits for all queued frames to flush to the buffered
// WAV writer, finalises the WAV header, and returns the recorded duration.
func (r *recorder) stop() (time.Duration, error) {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		for i := range r.rxLen {
			idx := (r.rxHead + i) % maxRecorderBacklog
			r.rx[idx].Release()
			r.rx[idx] = nil
		}
		r.rxLen, r.rxHead = 0, 0
		close(r.ch)
	}
	r.mu.Unlock()

	r.wg.Wait()
	if r.err != nil {
		return 0, r.err
	}
	return time.Duration(r.frames) * audio.FrameDuration, r.wav.Close()
}
