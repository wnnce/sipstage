package media

import (
	"encoding/binary"

	diagoaudio "github.com/emiago/diago/audio"
)

// G.711 by table: a payload byte decodes to one sample and a sample encodes
// to one byte, with no PCM byte buffer in between. The tables come from
// diago's codecs so the results match them exactly.
var (
	alawDecode, ulawDecode [256]int16
	alawEncode, ulawEncode [1 << 16]byte
)

func init() {
	var code [1]byte
	var pcm [2]byte
	for i := range 256 {
		code[0] = byte(i)
		_, _ = diagoaudio.DecodeAlawTo(pcm[:], code[:])
		alawDecode[i] = int16(binary.LittleEndian.Uint16(pcm[:])) //nolint:gosec // G115: a 16-bit sample
		_, _ = diagoaudio.DecodeUlawTo(pcm[:], code[:])
		ulawDecode[i] = int16(binary.LittleEndian.Uint16(pcm[:])) //nolint:gosec // G115: a 16-bit sample
	}
	for i := range 1 << 16 {
		binary.LittleEndian.PutUint16(pcm[:], uint16(i))
		_, _ = diagoaudio.EncodeAlawTo(code[:], pcm[:])
		alawEncode[i] = code[0]
		_, _ = diagoaudio.EncodeUlawTo(code[:], pcm[:])
		ulawEncode[i] = code[0]
	}
}

// g711 is G.711 by table; it keeps no state, so it is a value.
type g711 struct {
	dec *[256]int16
	enc *[1 << 16]byte
}

func (g g711) decode(dst []int16, payload []byte) []int16 {
	for _, c := range payload {
		dst = append(dst, g.dec[c])
	}
	return dst
}

func (g g711) encode(dst []byte, samples []int16) []byte {
	for _, s := range samples {
		dst = append(dst, g.enc[uint16(s)]) //nolint:gosec // G115: the sample's bit pattern indexes the table
	}
	return dst
}
