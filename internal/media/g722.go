package media

import "slices"

// G.722 (ITU-T G.722, 64 kbit/s mode): sub-band ADPCM on 16 kHz audio,
// one byte per pair of samples. The algorithm follows the ITU reference as
// adapted in SpanDSP (Steve Underwood, after the CMU 1993 public domain
// codec); the block names in the comments are the ITU ones. Encoder and
// decoder keep state between frames, so each direction of a call has its
// own.

// Quantiser and adaptation tables.
var (
	q6  = [32]int32{0, 35, 72, 110, 150, 190, 233, 276, 323, 370, 422, 473, 530, 587, 650, 714, 786, 858, 940, 1023, 1121, 1219, 1339, 1458, 1612, 1765, 1980, 2195, 2557, 2919, 0, 0}
	iln = [32]uint32{0, 63, 62, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 0}
	ilp = [32]uint32{0, 61, 60, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47, 46, 45, 44, 43, 42, 41, 40, 39, 38, 37, 36, 35, 34, 33, 32, 0}
	ilb = [32]int32{2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383, 2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834, 2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371, 3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008}
	qm4 = [16]int32{0, -20456, -12896, -8968, -6288, -4240, -2584, -1200, 20456, 12896, 8968, 6288, 4240, 2584, 1200, 0}
	qm6 = [64]int32{
		-136, -136, -136, -136, -24808, -21904, -19008, -16704,
		-14984, -13512, -12280, -11192, -10232, -9360, -8576, -7856,
		-7192, -6576, -6000, -5456, -4944, -4464, -4008, -3576,
		-3168, -2776, -2400, -2032, -1688, -1360, -1040, -728,
		24808, 21904, 19008, 16704, 14984, 13512, 12280, 11192,
		10232, 9360, 8576, 7856, 7192, 6576, 6000, 5456,
		4944, 4464, 4008, 3576, 3168, 2776, 2400, 2032,
		1688, 1360, 1040, 728, 432, 136, -432, -136,
	}
	qm2 = [4]int32{-7408, -1616, 7408, 1616}
	// Pre-composed wl[rl42[i]] and wh[rh2[i]] to avoid double table lookups.
	wl42 = [16]int32{-60, 3042, 1198, 538, 334, 172, 58, -30, 3042, 1198, 538, 334, 172, 58, -30, -60}
	wh2  = [4]int32{798, -214, 798, -214}
	ihn  = [3]uint32{0, 1, 0}
	ihp  = [3]uint32{0, 3, 2}
)

// qmfLine holds the 24-tap quadrature mirror filter delay line split into its
// odd and even 12-tap halves. Each buffer has 16 pairs of slack plus 4 lanes
// of tail room so SIMD can load 16 int16s at once and compaction happens only
// once every 16 sample pairs instead of every pair.
type qmfLine struct {
	odd  [32]int16
	even [32]int16
	pos  int
}

func (q *qmfLine) step(a, b int16) (sumOdd, sumEven int32) {
	p := q.pos
	q.odd[p+11] = a
	q.even[p+11] = b
	sumOdd, sumEven = qmfDot(q.odd[p:], q.even[p:])
	p++
	if p == 16 {
		copy(q.odd[:11], q.odd[16:27])
		copy(q.even[:11], q.even[16:27])
		p = 0
	}
	q.pos = p
	return sumOdd, sumEven
}

// qmfDotScalar computes the 12-tap symmetric QMF dot products for one sample
// pair using compile-time constant taps.
func qmfDotScalar(odd, even []int16) (sumOdd, sumEven int32) {
	_ = odd[11]
	_ = even[11]
	sumOdd = int32(odd[0])*3 - int32(odd[1])*11 + int32(odd[2])*12 + int32(odd[3])*32 -
		int32(odd[4])*210 + int32(odd[5])*951 + int32(odd[6])*3876 - int32(odd[7])*805 +
		int32(odd[8])*362 - int32(odd[9])*156 + int32(odd[10])*53 - int32(odd[11])*11
	sumEven = -int32(even[0])*11 + int32(even[1])*53 - int32(even[2])*156 + int32(even[3])*362 -
		int32(even[4])*805 + int32(even[5])*3876 + int32(even[6])*951 - int32(even[7])*210 +
		int32(even[8])*32 + int32(even[9])*12 - int32(even[10])*11 + int32(even[11])*3
	return sumOdd, sumEven
}

// band is the ADPCM predictor of one sub-band.
// d2 holds the 6-tap zero-predictor history already doubled and saturated
// (saturate(2*dx)), so FILTEZ avoids re-saturating each tap 6 times while
// preserving the exact sign of dx. Both d2 and b have 8 elements (taps 0..5
// live, 6..7 always zero) so AVX2 Int32x8 can update all 6 taps in parallel.
type band struct {
	s, sp, sz int32
	r1, r2    int32
	a1, a2    int32
	p1, p2    int32
	d2, b     [8]int32
	nb, det   int32
}

func saturate(v int32) int32 {
	return max(-32768, min(32767, v))
}

// scale updates the step size from the log scale factor (blocks 3L, 3H).
func (b *band) scale(limit, shift int32) {
	nb := max(0, min(limit, b.nb))
	b.nb = nb
	wd1 := uint32(nb>>6) & 31
	wd2 := shift - (nb >> 11)
	var wd3 int32
	if wd2 < 0 {
		wd3 = ilb[wd1] << -wd2
	} else {
		wd3 = ilb[wd1] >> wd2
	}
	b.det = wd3 << 2
}

// adaptZeroScalar runs UPZERO + DELAYA (zeros) + FILTEZ for the 6 zero taps.
// Note that b[i] is always in [-32768, 32767], so (b[i]*32640)>>15 is in
// [-32640, 32639] and adding ±128 never overflows int16.
func adaptZeroScalar(b *band, dx, d2New, step int32) int32 {
	d0, d1, d2, d3, d4, d5 := b.d2[0], b.d2[1], b.d2[2], b.d2[3], b.d2[4], b.d2[5]
	b0, b1, b2, b3, b4, b5 := b.b[0], b.b[1], b.b[2], b.b[3], b.b[4], b.b[5]

	// Branchless sign selection: if (d^dx) >= 0 then +step else -step.
	// Using arithmetic right shift: mask is 0 when same sign, -1 when opposite.
	u := func(bi, di int32) int32 {
		m := (di ^ dx) >> 31
		return ((step ^ m) - m) + (bi*32640)>>15
	}
	b5 = u(b5, d5)
	b4 = u(b4, d4)
	b3 = u(b3, d3)
	b2 = u(b2, d2)
	b1 = u(b1, d1)
	b0 = u(b0, d0)

	b.b[0], b.b[1], b.b[2], b.b[3], b.b[4], b.b[5] = b0, b1, b2, b3, b4, b5
	b.d2[0], b.d2[1], b.d2[2], b.d2[3], b.d2[4], b.d2[5] = d2New, d0, d1, d2, d3, d4

	sz := (b5*d4)>>15 + (b4*d3)>>15 + (b3*d2)>>15 + (b2*d1)>>15 + (b1*d0)>>15 + (b0*d2New)>>15
	return saturate(sz)
}

// adapt runs block 4: reconstruction, pole and zero predictor updates and
// the next prediction, from the quantised difference dx.
func (b *band) adapt(dx int32) {
	r0 := saturate(b.s + dx)
	p0 := saturate(b.sz + dx)
	p1, p2 := b.p1, b.p2

	// UPPOL2 (p0, p1, p2 are in [-32768, 32767], so (a^b) >= 0 matches sg[a] == sg[b]).
	wd1 := saturate(b.a1 << 2)
	wd2 := wd1
	if (p0 ^ p1) >= 0 {
		wd2 = -wd1
	}
	wd2 = min(wd2, 32767)
	wd3 := int32(-128)
	if (p0 ^ p2) >= 0 {
		wd3 = 128
	}
	wd3 += wd2 >> 7
	wd3 += (b.a2 * 32512) >> 15
	ap2 := max(-12288, min(12288, wd3))

	// UPPOL1
	wd1 = -192
	if (p0 ^ p1) >= 0 {
		wd1 = 192
	}
	ap1 := saturate(wd1 + (b.a1*32640)>>15)
	wd3 = saturate(15360 - ap2)
	ap1 = max(-wd3, min(wd3, ap1))

	// DELAYA (poles) + FILTEP
	r2 := b.r1
	b.r2, b.r1 = r2, r0
	b.p2, b.p1 = p1, p0
	b.a2, b.a1 = ap2, ap1
	b.sp = saturate((ap1*saturate(r0<<1))>>15 + (ap2*saturate(r2<<1))>>15)

	// UPZERO + DELAYA (zeros) + FILTEZ
	step := int32(128)
	if dx == 0 {
		step = 0
	}
	b.sz = adaptZero(b, dx, saturate(dx<<1), step)

	// PREDIC
	b.s = saturate(b.sp + b.sz)
}

// g722 is one direction of G.722 at 64 kbit/s.
type g722 struct {
	low, high band
	qmf       qmfLine
}

func newG722() *g722 {
	g := &g722{}
	g.low.det, g.high.det = 32, 8
	return g
}

// quantLowScalar finds the smallest i in [1, 30] with wd < (q6[i]*det)>>12
// using a branchless 5-step binary search (15+7+4+2+1 = 29).
func quantLowScalar(wd, det int32) uint32 {
	var idx uint32
	idx += (uint32(wd-(q6[idx+15]*det)>>12)>>31 - 1) & 15 //nolint:gosec // G115: sign bit of difference
	idx += (uint32(wd-(q6[idx+7]*det)>>12)>>31 - 1) & 7   //nolint:gosec // G115: sign bit of difference
	idx += (uint32(wd-(q6[idx+4]*det)>>12)>>31 - 1) & 4   //nolint:gosec // G115: sign bit of difference
	idx += (uint32(wd-(q6[idx+2]*det)>>12)>>31 - 1) & 2   //nolint:gosec // G115: sign bit of difference
	idx += (uint32(wd-(q6[idx+1]*det)>>12)>>31 - 1) & 1   //nolint:gosec // G115: sign bit of difference
	return idx + 1
}

// encode appends one byte per pair of samples to dst. An odd trailing
// sample is dropped; frames are always even.
func (g *g722) encode(dst []byte, samples []int16) []byte {
	pairs := len(samples) / 2
	if pairs == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, pairs)[:start+pairs]
	out := dst[start:]
	samples = samples[:pairs*2]

	for k := range pairs {
		// Transmit QMF: split into a low and a high band at 8 kHz each.
		sumOdd, sumEven := g.qmf.step(samples[2*k], samples[2*k+1])
		xlow := (sumEven + sumOdd) >> 14
		xhigh := (sumEven - sumOdd) >> 14

		// Low band: SUBTRA, QUANTL, INVQAL, LOGSCL, SCALEL.
		el := saturate(xlow - g.low.s)
		wd := el
		if el < 0 {
			wd = -(el + 1)
		}
		det := g.low.det
		i := quantLow(wd, det) & 31
		ilow := ilp[i]
		if el < 0 {
			ilow = iln[i]
		}
		ril := (ilow >> 2) & 15
		dlow := (det * qm4[ril]) >> 15
		g.low.nb = (g.low.nb*127)>>7 + wl42[ril]
		g.low.scale(18432, 8)
		g.low.adapt(dlow)

		// High band: SUBTRA, QUANTH, INVQAH, LOGSCH, SCALEH.
		eh := saturate(xhigh - g.high.s)
		wd = eh
		if eh < 0 {
			wd = -(eh + 1)
		}
		mih := uint32(1)
		if wd >= (564*g.high.det)>>12 {
			mih = 2
		}
		ihigh := ihp[mih]
		if eh < 0 {
			ihigh = ihn[mih]
		}
		ih := ihigh & 3
		dhigh := (g.high.det * qm2[ih]) >> 15
		g.high.nb = (g.high.nb*127)>>7 + wh2[ih]
		g.high.scale(22528, 10)
		g.high.adapt(dhigh)

		out[k] = byte(ihigh<<6 | ilow) //nolint:gosec // G115: 2 + 6 bits
	}
	return dst
}

// decode appends two samples per byte of payload to dst.
func (g *g722) decode(dst []int16, payload []byte) []int16 {
	n := len(payload)
	if n == 0 {
		return dst
	}
	start := len(dst)
	dst = slices.Grow(dst, 2*n)[:start+2*n]
	out := dst[start:]

	for k, code := range payload {
		ilow := uint32(code & 0x3f)
		ihigh := uint32(code>>6) & 0x03

		// Low band: INVQBL, RECONS, LIMIT, then the predictor update.
		rlow := max(-16384, min(16383, g.low.s+(g.low.det*qm6[ilow])>>15))
		ril := ilow >> 2
		dlow := (g.low.det * qm4[ril]) >> 15
		g.low.nb = (g.low.nb*127)>>7 + wl42[ril]
		g.low.scale(18432, 8)
		g.low.adapt(dlow)

		// High band: INVQAH, RECONS, LIMIT, then the predictor update.
		dhigh := (g.high.det * qm2[ihigh]) >> 15
		rhigh := max(-16384, min(16383, dhigh+g.high.s))
		g.high.nb = (g.high.nb*127)>>7 + wh2[ihigh]
		g.high.scale(22528, 10)
		g.high.adapt(dhigh)

		// Receive QMF: merge the bands back into 16 kHz. Both rlow+rhigh
		// ([-32768, 32766]) and rlow-rhigh ([-32767, 32767]) fit in int16.
		out2, out1 := g.qmf.step(int16(rlow+rhigh), int16(rlow-rhigh))
		out[2*k] = int16(saturate(out1 >> 11))   //nolint:gosec // G115: saturated
		out[2*k+1] = int16(saturate(out2 >> 11)) //nolint:gosec // G115: saturated
	}
	return dst
}
