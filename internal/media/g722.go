package media

// G.722 (ITU-T G.722, 64 kbit/s mode): sub-band ADPCM on 16 kHz audio,
// one byte per pair of samples. The structure follows the ITU reference as
// adapted in SpanDSP (Steve Underwood, after the CMU 1993 public domain
// codec); the block names in the comments are the ITU ones. Encoder and
// decoder keep state between frames, so each direction of a call has its
// own.

// qmfCoeffs are the 24-tap quadrature mirror filter, folded in half.
var qmfCoeffs = [12]int32{3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11}

// Quantiser and adaptation tables.
var (
	q6   = [32]int32{0, 35, 72, 110, 150, 190, 233, 276, 323, 370, 422, 473, 530, 587, 650, 714, 786, 858, 940, 1023, 1121, 1219, 1339, 1458, 1612, 1765, 1980, 2195, 2557, 2919, 0, 0}
	iln  = [32]int32{0, 63, 62, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 0}
	ilp  = [32]int32{0, 61, 60, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47, 46, 45, 44, 43, 42, 41, 40, 39, 38, 37, 36, 35, 34, 33, 32, 0}
	wl   = [8]int32{-60, -30, 58, 172, 334, 538, 1198, 3042}
	rl42 = [16]int32{0, 7, 6, 5, 4, 3, 2, 1, 7, 6, 5, 4, 3, 2, 1, 0}
	ilb  = [32]int32{2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383, 2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834, 2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371, 3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008}
	qm4  = [16]int32{0, -20456, -12896, -8968, -6288, -4240, -2584, -1200, 20456, 12896, 8968, 6288, 4240, 2584, 1200, 0}
	qm6  = [64]int32{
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
	ihn = [3]int32{0, 1, 0}
	ihp = [3]int32{0, 3, 2}
	wh  = [3]int32{0, -214, 798}
	rh2 = [4]int32{2, 1, 2, 1}
)

// band is the ADPCM predictor of one sub-band.
type band struct {
	s, sp, sz int32
	r, a, p   [3]int32
	d, b      [7]int32
	nb, det   int32
}

func saturate(v int32) int32 {
	return max(-32768, min(32767, v))
}

// scale updates the step size from the log scale factor (blocks 3L, 3H).
func (b *band) scale(limit, shift int32) {
	b.nb = max(0, min(limit, b.nb))
	wd1 := (b.nb >> 6) & 31
	wd2 := shift - (b.nb >> 11)
	var wd3 int32
	if wd2 < 0 {
		wd3 = ilb[wd1] << -wd2
	} else {
		wd3 = ilb[wd1] >> wd2
	}
	b.det = wd3 << 2
}

// adapt runs block 4: reconstruction, pole and zero predictor updates and
// the next prediction, from the quantised difference dx.
func (b *band) adapt(dx int32) {
	b.d[0] = dx
	b.r[0] = saturate(b.s + dx)
	b.p[0] = saturate(b.sz + dx)

	// UPPOL2
	var sg [7]int32
	for i := range 3 {
		sg[i] = b.p[i] >> 15
	}
	wd1 := saturate(b.a[1] << 2)
	wd2 := wd1
	if sg[0] == sg[1] {
		wd2 = -wd1
	}
	wd2 = min(wd2, 32767)
	wd3 := int32(-128)
	if sg[0] == sg[2] {
		wd3 = 128
	}
	wd3 += wd2 >> 7
	wd3 += (b.a[2] * 32512) >> 15
	var ap [3]int32
	ap[2] = max(-12288, min(12288, wd3))

	// UPPOL1
	wd1 = -192
	if sg[0] == sg[1] {
		wd1 = 192
	}
	wd2 = (b.a[1] * 32640) >> 15
	ap[1] = saturate(wd1 + wd2)
	wd3 = saturate(15360 - ap[2])
	ap[1] = max(-wd3, min(wd3, ap[1]))

	// UPZERO
	var bp [7]int32
	wd1 = 128
	if dx == 0 {
		wd1 = 0
	}
	sg[0] = dx >> 15
	for i := 1; i < 7; i++ {
		sg[i] = b.d[i] >> 15
		wd2 = -wd1
		if sg[i] == sg[0] {
			wd2 = wd1
		}
		wd3 = (b.b[i] * 32640) >> 15
		bp[i] = saturate(wd2 + wd3)
	}

	// DELAYA
	for i := 6; i > 0; i-- {
		b.d[i] = b.d[i-1]
		b.b[i] = bp[i]
	}
	for i := 2; i > 0; i-- {
		b.r[i] = b.r[i-1]
		b.p[i] = b.p[i-1]
		b.a[i] = ap[i]
	}

	// FILTEP
	wd1 = saturate(b.r[1] + b.r[1])
	wd1 = (b.a[1] * wd1) >> 15
	wd2 = saturate(b.r[2] + b.r[2])
	wd2 = (b.a[2] * wd2) >> 15
	b.sp = saturate(wd1 + wd2)

	// FILTEZ
	b.sz = 0
	for i := 6; i > 0; i-- {
		wd1 = saturate(b.d[i] + b.d[i])
		b.sz += (b.b[i] * wd1) >> 15
	}
	b.sz = saturate(b.sz)

	// PREDIC
	b.s = saturate(b.sp + b.sz)
}

// g722 is one direction of G.722 at 64 kbit/s.
type g722 struct {
	low, high band
	x         [24]int32 // QMF delay line
}

func newG722() *g722 {
	g := &g722{}
	g.low.det, g.high.det = 32, 8
	return g
}

// encode appends one byte per pair of samples to dst. An odd trailing
// sample is dropped; frames are always even.
func (g *g722) encode(dst []byte, samples []int16) []byte {
	for j := 0; j+1 < len(samples); j += 2 {
		// Transmit QMF: split into a low and a high band at 8 kHz each.
		copy(g.x[:22], g.x[2:])
		g.x[22], g.x[23] = int32(samples[j]), int32(samples[j+1])
		var sumEven, sumOdd int32
		for i := range 12 {
			sumOdd += g.x[2*i] * qmfCoeffs[i]
			sumEven += g.x[2*i+1] * qmfCoeffs[11-i]
		}
		xlow := (sumEven + sumOdd) >> 14
		xhigh := (sumEven - sumOdd) >> 14

		// Low band: SUBTRA, QUANTL, INVQAL, LOGSCL, SCALEL.
		el := saturate(xlow - g.low.s)
		wd := el
		if el < 0 {
			wd = -(el + 1)
		}
		i := 1
		for ; i < 30; i++ {
			if wd < (q6[i]*g.low.det)>>12 {
				break
			}
		}
		ilow := ilp[i]
		if el < 0 {
			ilow = iln[i]
		}
		ril := ilow >> 2
		dlow := (g.low.det * qm4[ril]) >> 15
		g.low.nb = (g.low.nb*127)>>7 + wl[rl42[ril]]
		g.low.scale(18432, 8)
		g.low.adapt(dlow)

		// High band: SUBTRA, QUANTH, INVQAH, LOGSCH, SCALEH.
		eh := saturate(xhigh - g.high.s)
		wd = eh
		if eh < 0 {
			wd = -(eh + 1)
		}
		mih := 1
		if wd >= (564*g.high.det)>>12 {
			mih = 2
		}
		ihigh := ihp[mih]
		if eh < 0 {
			ihigh = ihn[mih]
		}
		dhigh := (g.high.det * qm2[ihigh]) >> 15
		g.high.nb = (g.high.nb*127)>>7 + wh[rh2[ihigh]]
		g.high.scale(22528, 10)
		g.high.adapt(dhigh)

		dst = append(dst, byte(ihigh<<6|ilow)) //nolint:gosec // G115: 2 + 6 bits
	}
	return dst
}

// decode appends two samples per byte of payload to dst.
func (g *g722) decode(dst []int16, payload []byte) []int16 {
	for _, code := range payload {
		ilow := int32(code & 0x3f)
		ihigh := int32(code>>6) & 0x03

		// Low band: INVQBL, RECONS, LIMIT, then the predictor update.
		rlow := max(-16384, min(16383, g.low.s+(g.low.det*qm6[ilow])>>15))
		ril := ilow >> 2
		dlow := (g.low.det * qm4[ril]) >> 15
		g.low.nb = (g.low.nb*127)>>7 + wl[rl42[ril]]
		g.low.scale(18432, 8)
		g.low.adapt(dlow)

		// High band: INVQAH, RECONS, LIMIT, then the predictor update.
		dhigh := (g.high.det * qm2[ihigh]) >> 15
		rhigh := max(-16384, min(16383, dhigh+g.high.s))
		g.high.nb = (g.high.nb*127)>>7 + wh[rh2[ihigh]]
		g.high.scale(22528, 10)
		g.high.adapt(dhigh)

		// Receive QMF: merge the bands back into 16 kHz.
		copy(g.x[:22], g.x[2:])
		g.x[22], g.x[23] = rlow+rhigh, rlow-rhigh
		var out1, out2 int32
		for i := range 12 {
			out2 += g.x[2*i] * qmfCoeffs[i]
			out1 += g.x[2*i+1] * qmfCoeffs[11-i]
		}
		dst = append(dst, int16(saturate(out1>>11)), int16(saturate(out2>>11))) //nolint:gosec // G115: saturated
	}
	return dst
}
