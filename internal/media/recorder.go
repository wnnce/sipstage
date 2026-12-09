package media

import (
	"io"
	"sync"
	"time"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
)

// maxRecorderBacklog bounds received frames waiting for the next send slot.
const maxRecorderBacklog = 25

// recorder writes a stereo WAV at the call's sample rate: left is the remote party (received),
// right is the platform (sent). It is clocked by the send pacer: every slot
// writes the sent frame next to the oldest received frame, or silence, which
// keeps both channels aligned to within one frame.
type recorder struct {
	mu     sync.Mutex
	wav    *audio.WAVWriter
	rx     []*buf.Buffer[int16] // received samples waiting for their sent slot
	frames int
	err    error
	buf    []int16
}

func newRecorder(w io.WriteSeeker, rate int) (*recorder, error) {
	wav, err := audio.NewWAVWriter(w, audio.WAVFormat{Rate: rate, Channels: 2})
	if err != nil {
		return nil, err
	}
	return &recorder{wav: wav}, nil
}

// received queues one frame from the remote party.
// received keeps samples, whose reference it takes over, until the next
// sent slot pairs them.
func (r *recorder) received(samples *buf.Buffer[int16]) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rx) == maxRecorderBacklog {
		r.rx[0].Release()
		r.rx = r.rx[1:]
	}
	r.rx = append(r.rx, samples)
}

// sent writes one slot: the frame just sent and the oldest received frame.
func (r *recorder) sent(samples []int16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	var remote []int16
	if len(r.rx) > 0 {
		b := r.rx[0]
		r.rx = r.rx[1:]
		defer b.Release()
		remote = b.Data()
	}
	r.buf = r.buf[:0]
	for i, s := range samples {
		var left int16
		if i < len(remote) {
			left = remote[i]
		}
		r.buf = append(r.buf, left, s)
	}
	r.err = r.wav.Write(r.buf)
	r.frames++
}

// stop finalises the WAV header and returns the recorded duration.
func (r *recorder) stop() (time.Duration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.rx {
		b.Release()
	}
	r.rx = nil
	if r.err != nil {
		return 0, r.err
	}
	return time.Duration(r.frames) * audio.FrameDuration, r.wav.Close()
}
