package buf

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClass(t *testing.T) {
	for n, want := range map[int]int{0: 0, 1: 0, 64: 0, 65: 1, 128: 1, 160: 2, 320: 3, 8192: 7, 8193: -1} {
		assert.Equal(t, want, class(n), n)
	}
}

func TestGetFitsItsClass(t *testing.T) {
	b := Get[int16](160)
	assert.Equal(t, 160, b.Len())
	assert.Equal(t, 256, b.Cap())
	b.Resize(200)
	assert.Equal(t, 200, b.Len())
	b.Release()

	big := Get[byte](10000)
	assert.Equal(t, 10000, big.Len())
	assert.Equal(t, -1, big.class, "too large to pool")
	big.Release()
}

func TestReferenceCounting(t *testing.T) {
	b := Copy([]byte("frame"))
	assert.False(t, b.Shared())
	b.Retain()
	assert.True(t, b.Shared())
	b.Release()
	assert.False(t, b.Shared())
	assert.Equal(t, []byte("frame"), b.Data(), "still held once")
	b.Release()
	assert.Panics(t, b.Release, "a second release is a bug")
}

func TestRetainAfterReleasePanics(t *testing.T) {
	b := Get[byte](10)
	b.Release()
	assert.Panics(t, func() { b.Retain() })
}

// Mutable copies a shared buffer and leaves the other holder's view alone.
func TestMutableIsCopyOnWrite(t *testing.T) {
	b := Copy([]int16{1, 2, 3})
	assert.Same(t, b, b.Mutable(), "an exclusive buffer is written in place")

	other := b.Retain() // a second holder
	w := b.Mutable()
	require.NotSame(t, b, w)
	w.Data()[0] = 9
	assert.Equal(t, []int16{1, 2, 3}, other.Data(), "the other holder sees the original")
	assert.Equal(t, []int16{9, 2, 3}, w.Data())
	assert.False(t, other.Shared(), "Mutable released the writer's reference")
	other.Release()
	w.Release()
}

func TestBuffersAreReused(t *testing.T) {
	// sync.Pool keeps no promise, but within one goroutine and without a GC a
	// released buffer normally comes back.
	b := Get[byte](100)
	b.Release()
	again := Get[byte](100)
	defer again.Release()
	if again != b {
		t.Skip("the pool did not return the buffer; allowed, if rare")
	}
	assert.Equal(t, 100, again.Len())
}

func TestConcurrentHolders(t *testing.T) {
	b := Copy(make([]byte, 320))
	var wg sync.WaitGroup
	for range 8 {
		b.Retain()
		wg.Go(func() {
			_ = b.Data()[0]
			b.Release()
		})
	}
	wg.Wait()
	assert.False(t, b.Shared())
	b.Release()
}

func BenchmarkGetRelease(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		x := Get[byte](320)
		x.Release()
	}
}
