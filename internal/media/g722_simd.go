//go:build amd64 && goexperiment.simd

package media

import (
	"math/bits"
	"simd/archsimd"
)

var (
	g722UseAVX2 = archsimd.X86.AVX2()
	qmfFwdTaps  = [16]int16{3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11, 0, 0, 0, 0}
	qmfRevTaps  = [16]int16{-11, 53, -156, 362, -805, 3876, 951, -210, 32, 12, -11, 3, 0, 0, 0, 0}
	// Permute indices to shift lanes 0..4 into 1..5, lane 0 filled separately,
	// lanes 6..7 kept at lane 7 (which stays 0).
	zeroShiftIdx = [8]uint32{7, 0, 1, 2, 3, 4, 7, 7}
	// q6[1..29] split into four Int32x8 chunks (last 3 lanes masked off).
	q6v0 = [8]int32{35, 72, 110, 150, 190, 233, 276, 323}
	q6v1 = [8]int32{370, 422, 473, 530, 587, 650, 714, 786}
	q6v2 = [8]int32{858, 940, 1023, 1121, 1219, 1339, 1458, 1612}
	q6v3 = [8]int32{1765, 1980, 2195, 2557, 2919, 0, 0, 0}
)

// qmfDot computes the 12-tap QMF dot products with AVX2 VPMADDWD when
// available, falling back to qmfDotScalar otherwise.
func qmfDot(odd, even []int16) (sumOdd, sumEven int32) {
	if !g722UseAVX2 {
		return qmfDotScalar(odd, even)
	}
	pOdd := archsimd.LoadInt16x16(odd).DotProductPairs(archsimd.LoadInt16x16Array(&qmfFwdTaps))
	pEven := archsimd.LoadInt16x16(even).DotProductPairs(archsimd.LoadInt16x16Array(&qmfRevTaps))
	h := pOdd.ConcatAddPairsGrouped(pEven)
	s4 := h.GetLo().Add(h.GetHi())
	s2 := s4.ConcatAddPairs(s4)
	return s2.GetElem(0), s2.GetElem(1)
}

// adaptZero runs UPZERO + DELAYA (zeros) + FILTEZ across all 6 taps in
// parallel using AVX2 Int32x8.
func adaptZero(b *band, dx, d2New, step int32) int32 {
	if !g722UseAVX2 {
		return adaptZeroScalar(b, dx, d2New, step)
	}
	vd := archsimd.LoadInt32x8Array(&b.d2)
	vb := archsimd.LoadInt32x8Array(&b.b)

	// UPZERO: m is 0 when same sign, -1 when opposite; (step^m)-m yields ±step.
	m := vd.Xor(archsimd.BroadcastInt32x8(dx)).ShiftAllRight(31)
	vStep := archsimd.BroadcastInt32x8(step)
	wd2 := vStep.Xor(m).Sub(m)
	vb = wd2.Add(vb.Mul(archsimd.BroadcastInt32x8(32640)).ShiftAllRight(15))
	vb.StoreArray(&b.b)

	// DELAYA: shift d2[0..4] -> d2[1..5], insert d2New at lane 0, keep lanes 6..7 zero.
	vdNext := vd.Permute(archsimd.LoadUint32x8Array(&zeroShiftIdx))
	vdNext = vdNext.SetLo(vdNext.GetLo().SetElem(0, d2New))
	vdNext.StoreArray(&b.d2)

	// FILTEZ: lanes 6..7 of vdNext are 0, so horizontal sum covers taps 0..5.
	prod := vb.Mul(vdNext).ShiftAllRight(15)
	s4 := prod.GetLo().Add(prod.GetHi())
	s2 := s4.ConcatAddPairs(s4)
	return saturate(s2.GetElem(0) + s2.GetElem(1))
}

// quantLow compares wd against all 29 scaled q6 thresholds in parallel with
// AVX2 Int32x8 and counts matches via POPCNT.
func quantLow(wd, det int32) uint32 {
	if !g722UseAVX2 {
		return quantLowScalar(wd, det)
	}
	vWd := archsimd.BroadcastInt32x8(wd)
	vDet := archsimd.BroadcastInt32x8(det)
	m0 := vWd.GreaterEqual(archsimd.LoadInt32x8Array(&q6v0).Mul(vDet).ShiftAllRight(12)).ToBits()
	m1 := vWd.GreaterEqual(archsimd.LoadInt32x8Array(&q6v1).Mul(vDet).ShiftAllRight(12)).ToBits()
	m2 := vWd.GreaterEqual(archsimd.LoadInt32x8Array(&q6v2).Mul(vDet).ShiftAllRight(12)).ToBits()
	m3 := vWd.GreaterEqual(archsimd.LoadInt32x8Array(&q6v3).Mul(vDet).ShiftAllRight(12)).ToBits() & 0x1f
	mask := uint32(m0) | uint32(m1)<<8 | uint32(m2)<<16 | uint32(m3)<<24
	return uint32(bits.OnesCount32(mask)) + 1 //nolint:gosec // G115: popcount of 29 bits is in [0, 29]
}
