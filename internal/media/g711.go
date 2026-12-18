package media

import (
	"math/bits"
	"slices"
)

// G.711 (ITU-T G.711 A-law and u-law) via compact L1-friendly tables.
//
// Because ITU G.711 takes the ones' complement of negative samples before
// shifting (no carry from dropped LSBs):
//   - A-law discards the bottom 4 bits -> [4096]byte (4 KB), indexed by uint16(s)>>4.
//   - u-law discards the bottom 2 bits -> [16384]byte (16 KB), indexed by uint16(s)>>2.
//
// All four tables together fit inside a 32 KB L1 data cache (~21 KB total).
var (
	alawDecode = [256]int16{}
	ulawDecode = [256]int16{}
	alawEncode = [4096]byte{}
	ulawEncode = [16384]byte{}

	alawCodec codec = g711Alaw{}
	ulawCodec codec = g711Ulaw{}
)

func init() {
	for i := range 256 {
		c := byte(i)
		alawDecode[i] = decodeAlawSample(c)
		ulawDecode[i] = decodeUlawSample(c)
	}
	for i := range len(alawEncode) {
		alawEncode[i] = encodeAlawSample(int16(i << 4))
	}
	for i := range len(ulawEncode) {
		ulawEncode[i] = encodeUlawSample(int16(i << 2))
	}
}

func decodeAlawSample(code byte) int16 {
	c := code ^ 0x55
	t := int16(c&0x0f)<<4 + 8
	if seg := (c & 0x70) >> 4; seg != 0 {
		t = (t + 0x100) << (seg - 1)
	}
	if c&0x80 != 0 {
		return t
	}
	return -t
}

func decodeUlawSample(code byte) int16 {
	c := ^code
	t := int16(c&0x0f)<<3 + 0x84
	t <<= (c & 0x70) >> 4
	if c&0x80 != 0 {
		return 0x84 - t
	}
	return t - 0x84
}

func encodeAlawSample(s int16) byte {
	sign := ((^s) >> 8) & 0x80
	if sign == 0 {
		s = ^s
	}
	comp := s >> 4
	if comp > 15 {
		seg := int16(12 - bits.LeadingZeros16(uint16(comp))) //nolint:gosec // G115: comp is in [16, 2047]
		comp = (comp >> (seg - 1)) - 16 + seg<<4
	}
	return byte((sign | comp) ^ 0x55) //nolint:gosec // G115: 8-bit A-law code
}

func encodeUlawSample(s int16) byte {
	const (
		bias = 33
		clip = 0x1fff
	)
	sign := ((^s) >> 8) & 0x80
	if sign == 0 {
		s = ^s
	}
	v := min((s>>2)+bias, clip)
	seg := int16(16 - bits.LeadingZeros16(uint16(v>>5))) //nolint:gosec // G115: v is in [33, 8191]
	low := 0x0f - ((v >> seg) & 0x0f)
	return byte(sign | ((8 - seg) << 4) | low) //nolint:gosec // G115: 8-bit u-law code
}

type g711Alaw struct{}

func (g711Alaw) decode(dst []int16, payload []byte) []int16 {
	n := len(payload)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, n)[:start+n]
	out := dst[start:]
	for i, c := range payload {
		out[i] = alawDecode[c]
	}
	return dst
}

func (g711Alaw) encode(dst []byte, samples []int16) []byte {
	n := len(samples)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, n)[:start+n]
	out := dst[start:]
	for i, s := range samples {
		out[i] = alawEncode[uint16(s)>>4] //nolint:gosec // G115: top 12 bits of sample index the table
	}
	return dst
}

type g711Ulaw struct{}

func (g711Ulaw) decode(dst []int16, payload []byte) []int16 {
	n := len(payload)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, n)[:start+n]
	out := dst[start:]
	for i, c := range payload {
		out[i] = ulawDecode[c]
	}
	return dst
}

func (g711Ulaw) encode(dst []byte, samples []int16) []byte {
	n := len(samples)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, n)[:start+n]
	out := dst[start:]
	for i, s := range samples {
		out[i] = ulawEncode[uint16(s)>>2] //nolint:gosec // G115: top 14 bits of sample index the table
	}
	return dst
}
