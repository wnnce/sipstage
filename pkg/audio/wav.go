package audio

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// WAV errors.
var (
	ErrNotWAV            = errors.New("audio: not a RIFF/WAVE file")
	ErrUnsupportedFormat = errors.New("audio: only 16-bit PCM WAV is supported")
)

// WAVFormat describes 16-bit PCM audio.
type WAVFormat struct {
	Rate     int
	Channels int
}

const (
	wavHeaderSize = 44
	wavBufSize    = 64 << 10 // 64 KiB (~1-2 s of stereo telephony audio per flush)
)

// WAVWriter writes interleaved 16-bit PCM to a WAV file using an internal
// buffered writer so small 20 ms frames do not trigger a write syscall each.
// Sizes in the header are filled in by Close, so the destination must be
// seekable.
type WAVWriter struct {
	w      io.WriteSeeker
	bw     *bufio.Writer
	format WAVFormat
	bytes  uint32
	buf    []byte
}

// NewWAVWriter writes a provisional header and returns a buffered writer.
func NewWAVWriter(w io.WriteSeeker, format WAVFormat) (*WAVWriter, error) {
	ww := &WAVWriter{w: w, bw: bufio.NewWriterSize(w, wavBufSize), format: format}
	if err := ww.writeHeader(); err != nil {
		return nil, err
	}
	return ww, nil
}

// Write appends interleaved samples.
func (w *WAVWriter) Write(samples []int16) error {
	w.buf = EncodePCM16LE(w.buf[:0], samples)
	return w.WriteRaw(w.buf)
}

// WriteStereo interleaves left and right channels directly into little-endian
// PCM16 bytes and appends them to the buffered writer in one pass. If left is
// shorter than right, the missing tail is filled with silence.
func (w *WAVWriter) WriteStereo(left, right []int16) error {
	w.buf = EncodeStereoPCM16LE(w.buf[:0], left, right)
	return w.WriteRaw(w.buf)
}

// WriteRaw appends already-encoded little-endian 16-bit PCM bytes.
func (w *WAVWriter) WriteRaw(pcmLE []byte) error {
	n, err := w.bw.Write(pcmLE)
	w.bytes += uint32(n) //nolint:gosec // G115: n is bounded by len(pcmLE)
	if err != nil {
		return fmt.Errorf("audio: write wav: %w", err)
	}
	return nil
}

// EncodeStereoPCM16LE interleaves left and right samples as little-endian
// PCM16 and appends them to dst. Missing samples in left are zero-filled.
func EncodeStereoPCM16LE(dst []byte, left, right []int16) []byte {
	n := len(right)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 4*n)[:start+4*n]
	out := dst[start:]
	common := min(len(left), n)
	for i := range common {
		binary.LittleEndian.PutUint16(out[4*i:], uint16(left[i]))    //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(right[i])) //nolint:gosec // G115: PCM16 bit pattern
	}
	for i := common; i < n; i++ {
		binary.LittleEndian.PutUint16(out[4*i:], 0)
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(right[i])) //nolint:gosec // G115: PCM16 bit pattern
	}
	return dst
}

// Duration returns the length of audio written so far.
func (w *WAVWriter) Duration() float64 {
	return float64(w.bytes) / float64(2*w.format.Channels*w.format.Rate)
}

// Close flushes buffered audio and rewrites the header with the final sizes.
// It does not close the underlying writer.
func (w *WAVWriter) Close() error {
	if err := w.bw.Flush(); err != nil {
		return fmt.Errorf("audio: flush wav: %w", err)
	}
	if _, err := w.w.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("audio: seek wav header: %w", err)
	}
	if err := w.writeHeader(); err != nil {
		return err
	}
	_, err := w.w.Seek(0, io.SeekEnd)
	return err
}

func (w *WAVWriter) writeHeader() error {
	ch := uint16(w.format.Channels) //nolint:gosec // G115: channel count is 1 or 2
	rate := uint32(w.format.Rate)   //nolint:gosec // G115: sample rate is a small positive constant
	h := make([]byte, 0, wavHeaderSize)
	h = append(h, "RIFF"...)
	h = binary.LittleEndian.AppendUint32(h, 36+w.bytes)
	h = append(h, "WAVEfmt "...)
	h = binary.LittleEndian.AppendUint32(h, 16)
	h = binary.LittleEndian.AppendUint16(h, 1) // PCM
	h = binary.LittleEndian.AppendUint16(h, ch)
	h = binary.LittleEndian.AppendUint32(h, rate)
	h = binary.LittleEndian.AppendUint32(h, rate*uint32(ch)*2)
	h = binary.LittleEndian.AppendUint16(h, ch*2)
	h = binary.LittleEndian.AppendUint16(h, 16)
	h = append(h, "data"...)
	h = binary.LittleEndian.AppendUint32(h, w.bytes)
	if _, err := w.w.Write(h); err != nil {
		return fmt.Errorf("audio: write wav header: %w", err)
	}
	return nil
}

// ReadWAV parses a 16-bit PCM WAV file and returns its format and
// interleaved samples. Chunks other than "fmt " and "data" are skipped.
func ReadWAV(r io.Reader) (WAVFormat, []int16, error) {
	var riff [12]byte
	if _, err := io.ReadFull(r, riff[:]); err != nil {
		return WAVFormat{}, nil, ErrNotWAV
	}
	if string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WAVE" {
		return WAVFormat{}, nil, ErrNotWAV
	}

	var format WAVFormat
	haveFormat := false
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return WAVFormat{}, nil, fmt.Errorf("audio: wav has no data chunk: %w", err)
		}
		id, size := string(hdr[0:4]), binary.LittleEndian.Uint32(hdr[4:8])
		switch id {
		case "fmt ":
			body := make([]byte, size)
			if _, err := io.ReadFull(r, body); err != nil || size < 16 {
				return WAVFormat{}, nil, ErrNotWAV
			}
			if binary.LittleEndian.Uint16(body[0:]) != 1 || binary.LittleEndian.Uint16(body[14:]) != 16 {
				return WAVFormat{}, nil, ErrUnsupportedFormat
			}
			format = WAVFormat{
				Channels: int(binary.LittleEndian.Uint16(body[2:])),
				Rate:     int(binary.LittleEndian.Uint32(body[4:])),
			}
			haveFormat = true
		case "data":
			if !haveFormat {
				return WAVFormat{}, nil, ErrNotWAV
			}
			body, err := io.ReadAll(io.LimitReader(r, int64(size)))
			if err != nil {
				return WAVFormat{}, nil, fmt.Errorf("audio: read wav data: %w", err)
			}
			return format, DecodePCM16LE(nil, body), nil
		default:
			if _, err := io.CopyN(io.Discard, r, int64(size)+int64(size%2)); err != nil {
				return WAVFormat{}, nil, ErrNotWAV
			}
		}
	}
}

// ReadMonoWAV8k reads a mono 8 kHz 16-bit PCM WAV file, the format the
// platform sends.
func ReadMonoWAV8k(path string) ([]int16, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the caller chooses the file
	if err != nil {
		return nil, fmt.Errorf("audio: %w", err)
	}
	defer func() { _ = f.Close() }()
	format, samples, err := ReadWAV(f)
	if err != nil {
		return nil, err
	}
	if format.Channels != 1 || format.Rate != Rate8k {
		return nil, fmt.Errorf("audio: %s must be mono 8 kHz, got %d ch %d Hz: %w", path, format.Channels, format.Rate, ErrUnsupportedFormat)
	}
	return samples, nil
}
