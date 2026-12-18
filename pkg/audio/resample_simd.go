//go:build amd64 && goexperiment.simd

package audio

import "simd/archsimd"

var hbTaps = [16]int16{
	-68, 166, -330, 591, -1005, 1715, -3248, 10371,
	10371, -3248, 1715, -1005, 591, -330, 166, -68,
}

func hbDot16(w []int16) int32 {
	if !audioUseAVX2 {
		return hbDot16Scalar(w)
	}
	p := archsimd.LoadInt16x16(w).DotProductPairs(archsimd.LoadInt16x16Array(&hbTaps))
	s4 := p.GetLo().Add(p.GetHi())
	s2 := s4.ConcatAddPairs(s4)
	return s2.GetElem(0) + s2.GetElem(1)
}

// hbDot16x4 computes four consecutive 16-tap half-band dot products with AVX2
// VPMADDWD and reduces all four horizontally into one Int32x4.
func hbDot16x4(w []int16) (d0, d1, d2, d3 int32) {
	if !audioUseAVX2 {
		return hbDot16Scalar(w), hbDot16Scalar(w[1:]), hbDot16Scalar(w[2:]), hbDot16Scalar(w[3:])
	}
	taps := archsimd.LoadInt16x16Array(&hbTaps)
	v0 := archsimd.LoadInt16x16(w).DotProductPairs(taps)
	v1 := archsimd.LoadInt16x16(w[1:]).DotProductPairs(taps)
	v2 := archsimd.LoadInt16x16(w[2:]).DotProductPairs(taps)
	v3 := archsimd.LoadInt16x16(w[3:]).DotProductPairs(taps)
	h01 := v0.ConcatAddPairsGrouped(v1)
	h23 := v2.ConcatAddPairsGrouped(v3)
	p01 := h01.GetLo().Add(h01.GetHi())
	p23 := h23.GetLo().Add(h23.GetHi())
	res := p01.ConcatAddPairs(p23)
	return res.GetElem(0), res.GetElem(1), res.GetElem(2), res.GetElem(3)
}
