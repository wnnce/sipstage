//go:build amd64 && goexperiment.simd

package audio

import "simd/archsimd"

var audioUseAVX2 = archsimd.X86.AVX2()

// sumSquares computes the sum of squared samples with AVX2 VPMADDWD
// (16 samples per iteration), falling back to sumSquaresScalar otherwise.
func sumSquares(samples []int16) uint64 {
	if !audioUseAVX2 || len(samples) < 16 {
		return sumSquaresScalar(samples)
	}
	var acc0, acc1 archsimd.Uint64x4
	i := 0
	for ; i+16 <= len(samples); i += 16 {
		v := archsimd.LoadInt16x16(samples[i:])
		// VPMADDWD computes 8 pairs of s[2k]^2 + s[2k+1]^2. Even for
		// (-32768)^2 + (-32768)^2 = 2^31, the 32-bit pattern is exact as uint32.
		p := v.DotProductPairs(v).ToBits()
		acc0 = acc0.Add(p.GetLo().ExtendToUint64())
		acc1 = acc1.Add(p.GetHi().ExtendToUint64())
	}
	tot := acc0.Add(acc1)
	s2 := tot.GetLo().Add(tot.GetHi())
	sum := s2.GetElem(0) + s2.GetElem(1)
	if i < len(samples) {
		sum += sumSquaresScalar(samples[i:])
	}
	return sum
}
