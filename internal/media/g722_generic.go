//go:build !(amd64 && goexperiment.simd)

package media

func qmfDot(odd, even []int16) (sumOdd, sumEven int32) {
	return qmfDotScalar(odd, even)
}

func adaptZero(b *band, dx, d2New, step int32) int32 {
	return adaptZeroScalar(b, dx, d2New, step)
}

func quantLow(wd, det int32) uint32 {
	return quantLowScalar(wd, det)
}
