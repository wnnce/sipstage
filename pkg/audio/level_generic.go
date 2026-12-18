//go:build !(amd64 && goexperiment.simd)

package audio

func sumSquares(samples []int16) uint64 {
	return sumSquaresScalar(samples)
}
