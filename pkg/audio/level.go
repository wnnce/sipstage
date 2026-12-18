package audio

import "math"

// SilenceDBFS is reported for an empty or all-zero buffer.
const SilenceDBFS = -120.0

// fullScaleDB is 20 * math.Log10(32768).
const fullScaleDB = 90.30899869919436

// DBFS returns the RMS level of samples in dB relative to full scale.
func DBFS(samples []int16) float64 {
	if len(samples) == 0 {
		return SilenceDBFS
	}
	return dbfsFromSumSq(sumSquares(samples), len(samples))
}

func dbfsFromSumSq(sum uint64, n int) float64 {
	if sum == 0 || n == 0 {
		return SilenceDBFS
	}
	return max(10*math.Log10(float64(sum)/float64(n))-fullScaleDB, SilenceDBFS)
}

// sumSquaresScalar computes the sum of squared samples using 4-way unrolled
// integer multiply-accumulate to avoid per-sample int16->float64 conversions.
func sumSquaresScalar(samples []int16) uint64 {
	var s0, s1, s2, s3 uint64
	i := 0
	for ; i+3 < len(samples); i += 4 {
		a := int64(samples[i])
		b := int64(samples[i+1])
		c := int64(samples[i+2])
		d := int64(samples[i+3])
		s0 += uint64(a * a) //nolint:gosec // G115: square of int16 is non-negative
		s1 += uint64(b * b) //nolint:gosec // G115: square of int16 is non-negative
		s2 += uint64(c * c) //nolint:gosec // G115: square of int16 is non-negative
		s3 += uint64(d * d) //nolint:gosec // G115: square of int16 is non-negative
	}
	sum := s0 + s1 + s2 + s3
	for ; i < len(samples); i++ {
		v := int64(samples[i])
		sum += uint64(v * v) //nolint:gosec // G115: square of int16 is non-negative
	}
	return sum
}
