//go:build !(amd64 && goexperiment.simd)

package audio

func hbDot16(w []int16) int32 {
	return hbDot16Scalar(w)
}

func hbDot16x4(w []int16) (d0, d1, d2, d3 int32) {
	return hbDot16Scalar(w), hbDot16Scalar(w[1:]), hbDot16Scalar(w[2:]), hbDot16Scalar(w[3:])
}
