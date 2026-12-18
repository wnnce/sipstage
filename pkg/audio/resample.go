package audio

import (
	"encoding/binary"
	"slices"
)

// 31-tap linear-phase half-band FIR filter (Kaiser beta=4.5, Q14 fixed-point).
//
// Half-band symmetry makes all even non-zero taps zero and leaves 8 unique
// symmetric odd tap pairs (16 taps total, matching one AVX2 Int16x16 vector):
//   - Passband (0..3.4 kHz): < 0.22 dB ripple, exact unity DC gain (2*sum = 16384).
//   - Stopband (5.0..8.0 kHz): > 51 dB attenuation (anti-aliasing / anti-imaging).
//   - Group delay: 15 samples at 16 kHz (0.94 ms).
//   - Max |dot16| <= 32768 * 34990 = 1.15e9 < MaxInt32 (cannot overflow int32).
const (
	hbHistory  = 15
	hbDelayOdd = 8
	hbChunk    = 160 // one 20 ms 8 kHz frame (or 160 pairs = 320 16 kHz samples)
)

func clampInt16(v int32) int16 {
	return int16(max(-32768, min(32767, v)))
}

// hbDot16Scalar computes the 16-tap symmetric odd-polyphase half-band dot
// product using 8 compile-time constant multipliers.
func hbDot16Scalar(w []int16) int32 {
	_ = w[15]
	return (int32(w[7])+int32(w[8]))*10371 -
		(int32(w[6])+int32(w[9]))*3248 +
		(int32(w[5])+int32(w[10]))*1715 -
		(int32(w[4])+int32(w[11]))*1005 +
		(int32(w[3])+int32(w[12]))*591 -
		(int32(w[2])+int32(w[13]))*330 +
		(int32(w[1])+int32(w[14]))*166 -
		(int32(w[0])+int32(w[15]))*68
}

// Upsampler2x doubles the sample rate (8 kHz -> 16 kHz) using a stateful
// 31-tap half-band FIR filter. The zero value is ready to use.
type Upsampler2x struct {
	hist [hbHistory]int16
}

// Reset clears the filter history.
func (u *Upsampler2x) Reset() { u.hist = [hbHistory]int16{} }

// Process appends the 2x upsampled samples of src to dst.
func (u *Upsampler2x) Process(dst, src []int16) []int16 {
	if len(src) == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 2*len(src))[:start+2*len(src)]
	out := dst[start:]

	var work [hbHistory + hbChunk]int16
	for len(src) > 0 {
		n := min(len(src), hbChunk)
		copy(work[:hbHistory], u.hist[:])
		copy(work[hbHistory:], src[:n])
		u.upsampleChunk(out[:2*n], work[:hbHistory+n], n)
		copy(u.hist[:], work[n:n+hbHistory])
		src = src[n:]
		out = out[2*n:]
	}
	return dst
}

// ProcessPCM16LE upsamples src (8 kHz int16) and appends 16 kHz little-endian
// PCM16 bytes directly to dst without an intermediate sample buffer.
func (u *Upsampler2x) ProcessPCM16LE(dst []byte, src []int16) []byte {
	if len(src) == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 4*len(src))[:start+4*len(src)]
	out := dst[start:]

	var work [hbHistory + hbChunk]int16
	for len(src) > 0 {
		n := min(len(src), hbChunk)
		copy(work[:hbHistory], u.hist[:])
		copy(work[hbHistory:], src[:n])
		u.upsampleChunkLE(out[:4*n], work[:hbHistory+n], n)
		copy(u.hist[:], work[n:n+hbHistory])
		src = src[n:]
		out = out[4*n:]
	}
	return dst
}

// ProcessFromPCM16LE decodes 8 kHz little-endian PCM16 bytes from src and
// appends 2x upsampled 16 kHz samples directly to dst.
func (u *Upsampler2x) ProcessFromPCM16LE(dst []int16, src []byte) []int16 {
	total := len(src) / 2
	if total == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 2*total)[:start+2*total]
	out := dst[start:]

	var work [hbHistory + hbChunk]int16
	for total > 0 {
		n := min(total, hbChunk)
		copy(work[:hbHistory], u.hist[:])
		dst := work[hbHistory : hbHistory+n]
		for i := range dst {
			dst[i] = int16(binary.LittleEndian.Uint16(src[2*i:])) //nolint:gosec // G115: PCM16 bit pattern
		}
		u.upsampleChunk(out[:2*n], work[:hbHistory+n], n)
		copy(u.hist[:], work[n:n+hbHistory])
		src = src[2*n:]
		out = out[2*n:]
		total -= n
	}
	return dst
}

func (u *Upsampler2x) upsampleChunk(out, work []int16, n int) {
	i := 0
	for ; i+4 <= n; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(work[i:])
		out[2*i] = work[i+7]
		out[2*i+1] = clampInt16((d0 + 8192) >> 14)
		out[2*i+2] = work[i+8]
		out[2*i+3] = clampInt16((d1 + 8192) >> 14)
		out[2*i+4] = work[i+9]
		out[2*i+5] = clampInt16((d2 + 8192) >> 14)
		out[2*i+6] = work[i+10]
		out[2*i+7] = clampInt16((d3 + 8192) >> 14)
	}
	for ; i < n; i++ {
		out[2*i] = work[i+7]
		out[2*i+1] = clampInt16((hbDot16(work[i:]) + 8192) >> 14)
	}
}

func (u *Upsampler2x) upsampleChunkLE(out []byte, work []int16, n int) {
	i := 0
	for ; i+4 <= n; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(work[i:])
		binary.LittleEndian.PutUint16(out[4*i:], uint16(work[i+7]))                    //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(clampInt16((d0+8192)>>14)))  //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+4:], uint16(work[i+8]))                  //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+6:], uint16(clampInt16((d1+8192)>>14)))  //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+8:], uint16(work[i+9]))                  //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+10:], uint16(clampInt16((d2+8192)>>14))) //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+12:], uint16(work[i+10]))                //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+14:], uint16(clampInt16((d3+8192)>>14))) //nolint:gosec // G115: PCM16 bit pattern
	}
	for ; i < n; i++ {
		binary.LittleEndian.PutUint16(out[4*i:], uint16(work[i+7]))                                  //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(clampInt16((hbDot16(work[i:])+8192)>>14))) //nolint:gosec // G115: PCM16 bit pattern
	}
}

// Downsampler2x halves the sample rate (16 kHz -> 8 kHz) using a stateful
// 31-tap half-band FIR anti-aliasing filter. The zero value is ready to use.
type Downsampler2x struct {
	evenHist [hbHistory]int16
	oddHist  [hbDelayOdd]int16
}

// Reset clears the filter history.
func (d *Downsampler2x) Reset() {
	d.evenHist = [hbHistory]int16{}
	d.oddHist = [hbDelayOdd]int16{}
}

// Process appends the 2x downsampled samples of src to dst.
// A trailing odd sample is ignored.
func (d *Downsampler2x) Process(dst, src []int16) []int16 {
	pairs := len(src) / 2
	if pairs == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, pairs)[:start+pairs]
	out := dst[start:]

	var even [hbHistory + hbChunk]int16
	var odd [hbDelayOdd + hbChunk]int16
	for pairs > 0 {
		n := min(pairs, hbChunk)
		copy(even[:hbHistory], d.evenHist[:])
		copy(odd[:hbDelayOdd], d.oddHist[:])
		evenDst := even[hbHistory : hbHistory+n]
		oddDst := odd[hbDelayOdd : hbDelayOdd+n]
		for i := range n {
			evenDst[i] = src[2*i]
			oddDst[i] = src[2*i+1]
		}
		d.downsampleChunk(out[:n], even[:hbHistory+n], odd[:hbDelayOdd+n], n)
		copy(d.evenHist[:], even[n:n+hbHistory])
		copy(d.oddHist[:], odd[n:n+hbDelayOdd])
		src = src[2*n:]
		out = out[n:]
		pairs -= n
	}
	return dst
}

// ProcessPCM16LE downsamples src (16 kHz int16) and appends 8 kHz little-endian
// PCM16 bytes directly to dst without an intermediate sample buffer.
func (d *Downsampler2x) ProcessPCM16LE(dst []byte, src []int16) []byte {
	pairs := len(src) / 2
	if pairs == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 2*pairs)[:start+2*pairs]
	out := dst[start:]

	var even [hbHistory + hbChunk]int16
	var odd [hbDelayOdd + hbChunk]int16
	for pairs > 0 {
		n := min(pairs, hbChunk)
		copy(even[:hbHistory], d.evenHist[:])
		copy(odd[:hbDelayOdd], d.oddHist[:])
		evenDst := even[hbHistory : hbHistory+n]
		oddDst := odd[hbDelayOdd : hbDelayOdd+n]
		for i := range n {
			evenDst[i] = src[2*i]
			oddDst[i] = src[2*i+1]
		}
		d.downsampleChunkLE(out[:2*n], even[:hbHistory+n], odd[:hbDelayOdd+n], n)
		copy(d.evenHist[:], even[n:n+hbHistory])
		copy(d.oddHist[:], odd[n:n+hbDelayOdd])
		src = src[2*n:]
		out = out[2*n:]
		pairs -= n
	}
	return dst
}

// ProcessFromPCM16LE decodes 16 kHz little-endian PCM16 bytes from src and
// appends 2x downsampled 8 kHz samples directly to dst.
func (d *Downsampler2x) ProcessFromPCM16LE(dst []int16, src []byte) []int16 {
	pairs := len(src) / 4
	if pairs == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, pairs)[:start+pairs]
	out := dst[start:]

	var even [hbHistory + hbChunk]int16
	var odd [hbDelayOdd + hbChunk]int16
	for pairs > 0 {
		n := min(pairs, hbChunk)
		copy(even[:hbHistory], d.evenHist[:])
		copy(odd[:hbDelayOdd], d.oddHist[:])
		evenDst := even[hbHistory : hbHistory+n]
		oddDst := odd[hbDelayOdd : hbDelayOdd+n]
		for i := range n {
			evenDst[i] = int16(binary.LittleEndian.Uint16(src[4*i:]))  //nolint:gosec // G115: PCM16 bit pattern
			oddDst[i] = int16(binary.LittleEndian.Uint16(src[4*i+2:])) //nolint:gosec // G115: PCM16 bit pattern
		}
		d.downsampleChunk(out[:n], even[:hbHistory+n], odd[:hbDelayOdd+n], n)
		copy(d.evenHist[:], even[n:n+hbHistory])
		copy(d.oddHist[:], odd[n:n+hbDelayOdd])
		src = src[4*n:]
		out = out[n:]
		pairs -= n
	}
	return dst
}

func (d *Downsampler2x) downsampleChunk(out, even, odd []int16, n int) {
	i := 0
	for ; i+4 <= n; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(even[i:])
		out[i] = clampInt16((int32(odd[i])<<14 + d0 + 16384) >> 15)
		out[i+1] = clampInt16((int32(odd[i+1])<<14 + d1 + 16384) >> 15)
		out[i+2] = clampInt16((int32(odd[i+2])<<14 + d2 + 16384) >> 15)
		out[i+3] = clampInt16((int32(odd[i+3])<<14 + d3 + 16384) >> 15)
	}
	for ; i < n; i++ {
		out[i] = clampInt16((int32(odd[i])<<14 + hbDot16(even[i:]) + 16384) >> 15)
	}
}

func (d *Downsampler2x) downsampleChunkLE(out []byte, even, odd []int16, n int) {
	i := 0
	for ; i+4 <= n; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(even[i:])
		binary.LittleEndian.PutUint16(out[2*i:], uint16(clampInt16((int32(odd[i])<<14+d0+16384)>>15)))     //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[2*i+2:], uint16(clampInt16((int32(odd[i+1])<<14+d1+16384)>>15))) //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[2*i+4:], uint16(clampInt16((int32(odd[i+2])<<14+d2+16384)>>15))) //nolint:gosec // G115: PCM16 bit pattern
		binary.LittleEndian.PutUint16(out[2*i+6:], uint16(clampInt16((int32(odd[i+3])<<14+d3+16384)>>15))) //nolint:gosec // G115: PCM16 bit pattern
	}
	for ; i < n; i++ {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(clampInt16((int32(odd[i])<<14+hbDot16(even[i:])+16384)>>15))) //nolint:gosec // G115: PCM16 bit pattern
	}
}

// Upsample2x doubles the sample rate of a complete clip (8 kHz -> 16 kHz)
// using a zero-phase 31-tap half-band FIR filter with clamped edges.
// For frame-by-frame streaming audio, use Upsampler2x to keep state across frames.
func Upsample2x(dst, src []int16) []int16 {
	n := len(src)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 2*n)[:start+2*n]
	out := dst[start:]

	var win [16]int16
	at := func(idx int) int16 {
		return src[max(0, min(n-1, idx))]
	}
	leftEnd := min(7, n)
	for i := range leftEnd {
		for k := range 16 {
			win[k] = at(i - 7 + k)
		}
		out[2*i] = src[i]
		out[2*i+1] = clampInt16((hbDot16(win[:]) + 8192) >> 14)
	}
	midEnd := max(leftEnd, n-8)
	i := leftEnd
	for ; i+4 <= midEnd; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(src[i-7:])
		out[2*i] = src[i]
		out[2*i+1] = clampInt16((d0 + 8192) >> 14)
		out[2*i+2] = src[i+1]
		out[2*i+3] = clampInt16((d1 + 8192) >> 14)
		out[2*i+4] = src[i+2]
		out[2*i+5] = clampInt16((d2 + 8192) >> 14)
		out[2*i+6] = src[i+3]
		out[2*i+7] = clampInt16((d3 + 8192) >> 14)
	}
	for ; i < midEnd; i++ {
		out[2*i] = src[i]
		out[2*i+1] = clampInt16((hbDot16(src[i-7:]) + 8192) >> 14)
	}
	for ; i < n; i++ {
		for k := range 16 {
			win[k] = at(i - 7 + k)
		}
		out[2*i] = src[i]
		out[2*i+1] = clampInt16((hbDot16(win[:]) + 8192) >> 14)
	}
	return dst
}

// Downsample2x halves the sample rate of a complete clip (16 kHz -> 8 kHz)
// using a zero-phase 31-tap half-band FIR anti-aliasing filter with clamped edges.
// For frame-by-frame streaming audio, use Downsampler2x to keep state across frames.
func Downsample2x(dst, src []int16) []int16 {
	pairs := len(src) / 2
	if pairs == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, pairs)[:start+pairs]
	out := dst[start:]

	// Collect odd-indexed samples into a contiguous slice with 8-sample clamped
	// padding on each side so the interior runs the same 16-tap dot kernel.
	var oddBuf [hbChunk + 16]int16
	var odd []int16
	if pairs <= hbChunk {
		odd = oddBuf[:pairs+16]
	} else {
		odd = make([]int16, pairs+16)
	}
	firstOdd, lastOdd := src[1], src[2*pairs-1]
	for k := range 8 {
		odd[k] = firstOdd
		odd[8+pairs+k] = lastOdd
	}
	for i := range pairs {
		odd[8+i] = src[2*i+1]
	}

	i := 0
	for ; i+4 <= pairs; i += 4 {
		d0, d1, d2, d3 := hbDot16x4(odd[i:])
		out[i] = clampInt16((int32(src[2*i])<<14 + d0 + 16384) >> 15)
		out[i+1] = clampInt16((int32(src[2*i+2])<<14 + d1 + 16384) >> 15)
		out[i+2] = clampInt16((int32(src[2*i+4])<<14 + d2 + 16384) >> 15)
		out[i+3] = clampInt16((int32(src[2*i+6])<<14 + d3 + 16384) >> 15)
	}
	for ; i < pairs; i++ {
		out[i] = clampInt16((int32(src[2*i])<<14 + hbDot16(odd[i:]) + 16384) >> 15)
	}
	return dst
}
