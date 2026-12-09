package audio

// Upsample2x doubles the sample rate by linear interpolation (8 kHz -> 16 kHz).
func Upsample2x(dst, src []int16) []int16 {
	for i, s := range src {
		next := s
		if i+1 < len(src) {
			next = src[i+1]
		}
		dst = append(dst, s, int16((int32(s)+int32(next))/2)) //nolint:gosec // G115: the mean of two int16 fits
	}
	return dst
}

// Downsample2x halves the sample rate by averaging sample pairs (16 kHz -> 8 kHz).
// Averaging is a crude low-pass filter, adequate for narrowband telephony.
func Downsample2x(dst, src []int16) []int16 {
	for i := 0; i+1 < len(src); i += 2 {
		dst = append(dst, int16((int32(src[i])+int32(src[i+1]))/2)) //nolint:gosec // G115: the mean of two int16 fits
	}
	return dst
}
