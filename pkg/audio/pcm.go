// Package audio provides small, dependency-free helpers for telephone audio:
// PCM conversion, level measurement, speech detection, resampling and WAV I/O.
//
// The platform uses these to implement opt-in media features, and consumers
// may use them directly on the audio stream they receive.
package audio

import (
	"encoding/binary"
	"math"
	"time"
)

// Telephone audio constants.
const (
	// Rate8k is the G.711 sample rate.
	Rate8k = 8000
	// Rate16k is the wideband rate consumers may send or receive.
	Rate16k = 16000
	// FrameDuration is the packetisation interval used everywhere.
	FrameDuration = 20 * time.Millisecond
	// FrameSamples8k is the number of samples in one 8 kHz frame.
	FrameSamples8k = Rate8k / 50
)

// SamplesPerFrame returns the number of samples in one frame at rate.
func SamplesPerFrame(rate int) int { return rate / 50 }

// DecodePCM16LE appends the samples encoded in b (little-endian int16) to dst.
// A trailing odd byte is ignored.
func DecodePCM16LE(dst []int16, b []byte) []int16 {
	for i := 0; i+1 < len(b); i += 2 {
		dst = append(dst, int16(binary.LittleEndian.Uint16(b[i:]))) //nolint:gosec // G115: reinterpreting the 16-bit sample is intended
	}
	return dst
}

// EncodePCM16LE appends samples to dst as little-endian int16.
func EncodePCM16LE(dst []byte, samples []int16) []byte {
	for _, s := range samples {
		dst = binary.LittleEndian.AppendUint16(dst, uint16(s)) //nolint:gosec // G115: reinterpreting the 16-bit sample is intended
	}
	return dst
}

// Tone returns a sine wave of the given frequency, duration and peak amplitude.
func Tone(freqHz float64, d time.Duration, rate int, amplitude int16) []int16 {
	n := int(d.Seconds() * float64(rate))
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(float64(amplitude) * math.Sin(2*math.Pi*freqHz*float64(i)/float64(rate)))
	}
	return out
}
