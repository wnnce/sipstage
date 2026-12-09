package audio

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type chunk struct {
	id   string
	body []byte
}

// riff builds a RIFF/WAVE file from chunks, padding odd-sized ones.
func riff(chunks ...chunk) []byte {
	var body []byte
	body = append(body, "WAVE"...)
	for _, c := range chunks {
		body = append(body, c.id...)
		body = binary.LittleEndian.AppendUint32(body, uint32(len(c.body)))
		body = append(body, c.body...)
		if len(c.body)%2 == 1 {
			body = append(body, 0)
		}
	}
	out := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...)
	return append(out, body...)
}

// fmtChunk describes PCM with the given tag, channels, rate and bit depth.
func fmtChunk(tag, channels uint16, rate uint32, bits uint16) chunk {
	b := binary.LittleEndian.AppendUint16(nil, tag)
	b = binary.LittleEndian.AppendUint16(b, channels)
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, rate*uint32(channels)*uint32(bits)/8)
	b = binary.LittleEndian.AppendUint16(b, channels*bits/8)
	b = binary.LittleEndian.AppendUint16(b, bits)
	return chunk{"fmt ", b}
}

func dataChunk(samples ...int16) chunk {
	return chunk{"data", EncodePCM16LE(nil, samples)}
}

func TestReadWAV(t *testing.T) {
	mono8k := fmtChunk(1, 1, Rate8k, 16)
	for _, tc := range []struct {
		name    string
		file    []byte
		format  WAVFormat
		samples []int16
		err     error
	}{
		{
			name:    "plain",
			file:    riff(mono8k, dataChunk(1, -2, 3)),
			format:  WAVFormat{Rate: Rate8k, Channels: 1},
			samples: []int16{1, -2, 3},
		},
		{
			name:    "odd-sized chunk before data is skipped with its pad byte",
			file:    riff(mono8k, chunk{"LIST", []byte("abc")}, dataChunk(7)),
			format:  WAVFormat{Rate: Rate8k, Channels: 1},
			samples: []int16{7},
		},
		{
			name:    "extended fmt chunk",
			file:    riff(chunk{"fmt ", append(fmtChunk(1, 2, 16000, 16).body, 0, 0)}, dataChunk(1, 2)),
			format:  WAVFormat{Rate: 16000, Channels: 2},
			samples: []int16{1, 2},
		},
		{name: "too short", file: []byte("RIFF"), err: ErrNotWAV},
		{name: "not wave", file: append([]byte("RIFF\x04\x00\x00\x00AVI "), make([]byte, 8)...), err: ErrNotWAV},
		{name: "data before fmt", file: riff(dataChunk(1), mono8k), err: ErrNotWAV},
		{name: "short fmt chunk", file: riff(chunk{"fmt ", make([]byte, 10)}, dataChunk(1)), err: ErrNotWAV},
		{name: "float samples", file: riff(fmtChunk(3, 1, Rate8k, 32), dataChunk(1)), err: ErrUnsupportedFormat},
		{name: "8-bit samples", file: riff(fmtChunk(1, 1, Rate8k, 8), dataChunk(1)), err: ErrUnsupportedFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format, samples, err := ReadWAV(bytes.NewReader(tc.file))
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.format, format)
			assert.Equal(t, tc.samples, samples)
		})
	}
	t.Run("no data chunk", func(t *testing.T) {
		_, _, err := ReadWAV(bytes.NewReader(riff(mono8k)))
		assert.ErrorContains(t, err, "no data chunk")
	})
}

func TestReadMonoWAV8k(t *testing.T) {
	write := func(t *testing.T, file []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "prompt.wav")
		require.NoError(t, os.WriteFile(path, file, 0o600))
		return path
	}

	t.Run("mono 8 kHz", func(t *testing.T) {
		samples, err := ReadMonoWAV8k(write(t, riff(fmtChunk(1, 1, Rate8k, 16), dataChunk(5, -5))))
		require.NoError(t, err)
		assert.Equal(t, []int16{5, -5}, samples)
	})
	for name, format := range map[string]chunk{
		"stereo":       fmtChunk(1, 2, Rate8k, 16),
		"16 kHz":       fmtChunk(1, 1, 16000, 16),
		"stereo 16kHz": fmtChunk(1, 2, 16000, 16),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadMonoWAV8k(write(t, riff(format, dataChunk(1, 2))))
			assert.ErrorIs(t, err, ErrUnsupportedFormat)
		})
	}
	t.Run("not a wav file", func(t *testing.T) {
		_, err := ReadMonoWAV8k(write(t, []byte("hello")))
		assert.ErrorIs(t, err, ErrNotWAV)
	})
	t.Run("missing file", func(t *testing.T) {
		_, err := ReadMonoWAV8k(filepath.Join(t.TempDir(), "missing.wav"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}
