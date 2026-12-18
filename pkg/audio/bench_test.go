package audio

import (
	"testing"
	"time"
)

func BenchmarkDBFS8k(b *testing.B) {
	s := Tone(440, FrameDuration, Rate8k, 12000)
	b.ReportAllocs()
	b.ResetTimer()
	var sink float64
	for range b.N {
		sink = DBFS(s)
	}
	_ = sink
}

func BenchmarkDBFS16k(b *testing.B) {
	s := Tone(440, FrameDuration, Rate16k, 12000)
	b.ReportAllocs()
	b.ResetTimer()
	var sink float64
	for range b.N {
		sink = DBFS(s)
	}
	_ = sink
}

func BenchmarkSpeechDetectorFeed8k(b *testing.B) {
	s := Tone(440, FrameDuration, Rate8k, 3000)
	d := NewSpeechDetector(DefaultSpeechConfig())
	// Warm up into speaking state so steady-state frames do not emit edges.
	for i := range 10 {
		d.Feed(s, time.Duration(i)*FrameDuration, FrameDuration)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		d.Feed(s, time.Duration(i)*FrameDuration, FrameDuration)
	}
}

func BenchmarkDecodePCM16LE8k(b *testing.B) {
	raw := EncodePCM16LE(nil, Tone(440, FrameDuration, Rate8k, 12000))
	dst := make([]int16, 0, FrameSamples8k)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = DecodePCM16LE(dst[:0], raw)
	}
}

func BenchmarkEncodePCM16LE8k(b *testing.B) {
	s := Tone(440, FrameDuration, Rate8k, 12000)
	dst := make([]byte, 0, 2*FrameSamples8k)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = EncodePCM16LE(dst[:0], s)
	}
}

func BenchmarkUpsampler2x(b *testing.B) {
	s := Tone(440, FrameDuration, Rate8k, 12000)
	var up Upsampler2x
	dst := make([]int16, 0, SamplesPerFrame(Rate16k))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = up.Process(dst[:0], s)
	}
}

func BenchmarkUpsampler2xPCM16LE(b *testing.B) {
	s := Tone(440, FrameDuration, Rate8k, 12000)
	var up Upsampler2x
	dst := make([]byte, 0, 2*SamplesPerFrame(Rate16k))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = up.ProcessPCM16LE(dst[:0], s)
	}
}

func BenchmarkDownsampler2x(b *testing.B) {
	s := Tone(440, FrameDuration, Rate16k, 12000)
	var ds Downsampler2x
	dst := make([]int16, 0, FrameSamples8k)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = ds.Process(dst[:0], s)
	}
}

func BenchmarkDownsampler2xFromPCM16LE(b *testing.B) {
	raw := EncodePCM16LE(nil, Tone(440, FrameDuration, Rate16k, 12000))
	var ds Downsampler2x
	dst := make([]int16, 0, FrameSamples8k)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst = ds.ProcessFromPCM16LE(dst[:0], raw)
	}
}
