package audio

import "math"

// SilenceDBFS is reported for an empty or all-zero buffer.
const SilenceDBFS = -120.0

// DBFS returns the RMS level of samples in dB relative to full scale.
func DBFS(samples []int16) float64 {
	if len(samples) == 0 {
		return SilenceDBFS
	}
	var sum float64
	for _, s := range samples {
		f := float64(s)
		sum += f * f
	}
	rms := math.Sqrt(sum / float64(len(samples)))
	if rms == 0 {
		return SilenceDBFS
	}
	return max(20*math.Log10(rms/32768), SilenceDBFS)
}
