package media

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
)

// The vectors come from FFmpeg, an independent G.722 implementation:
//
//	ffmpeg -f lavfi -i "aevalsrc=0.3*sin(2*PI*440*t)+0.2*sin(2*PI*3100*t)+0.1*sin(2*PI*6200*t)*gt(t\,0.1):s=16000:d=0.25" \
//	  -f s16le -acodec pcm_s16le g722_input.raw
//	ffmpeg -f s16le -ar 16000 -ac 1 -i g722_input.raw -acodec g722 -f g722 g722_ffmpeg.g722
//	ffmpeg -f g722 -i g722_ffmpeg.g722 -f s16le -acodec pcm_s16le g722_ffmpeg_decoded.raw
func readVector(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return b
}

func TestG722MatchesFFmpeg(t *testing.T) {
	input := audio.DecodePCM16LE(nil, readVector(t, "g722_input.raw"))
	encoded := readVector(t, "g722_ffmpeg.g722")
	decoded := audio.DecodePCM16LE(nil, readVector(t, "g722_ffmpeg_decoded.raw"))

	assert.Equal(t, encoded, newG722().encode(nil, input), "the encoder is bit exact")
	assert.Equal(t, decoded, newG722().decode(nil, encoded), "the decoder is bit exact")
}

// State carries over between frames: encoding frame by frame gives the
// same stream as encoding all at once.
func TestG722FrameByFrame(t *testing.T) {
	input := audio.DecodePCM16LE(nil, readVector(t, "g722_input.raw"))
	enc, dec := newG722(), newG722()
	var stream []byte
	var out []int16
	for i := 0; i+320 <= len(input); i += 320 {
		frame := enc.encode(nil, input[i:i+320])
		require.Len(t, frame, 160)
		stream = append(stream, frame...)
		out = dec.decode(out, frame)
	}
	assert.Equal(t, newG722().encode(nil, input[:len(stream)*2]), stream)
	assert.Equal(t, newG722().decode(nil, stream), out)
}
