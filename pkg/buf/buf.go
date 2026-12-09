// Package buf recycles the short-lived buffers of the media path: audio
// frames are made fifty times a second per call, and allocating each one
// keeps the garbage collector busy.
//
// A Buffer is reference counted. Get returns it with one reference; whoever
// keeps it past handing it on calls Retain, and every holder calls Release
// when done. The last Release returns it to its pool. While a buffer has more
// than one holder it is shared and must be treated as read-only; Mutable
// returns one that is safe to write, copying if needed (copy-on-write).
//
// Releasing is an optimisation: a buffer that is never released is simply
// collected. Using a buffer after releasing it is a bug, as is releasing it
// twice, which panics.
package buf

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

// Recycler resets a value before it goes back to its pool.
type Recycler interface {
	Recycle()
}

// Pool is a typed sync.Pool whose values are recycled when put back.
type Pool[T Recycler] struct {
	p sync.Pool
}

// NewPool returns a pool that makes new values with newValue.
func NewPool[T Recycler](newValue func() T) *Pool[T] {
	return &Pool[T]{p: sync.Pool{New: func() any { return newValue() }}}
}

// Get returns a value from the pool, or a new one.
func (p *Pool[T]) Get() T { return p.p.Get().(T) }

// Put recycles v and returns it to the pool.
func (p *Pool[T]) Put(v T) {
	v.Recycle()
	p.p.Put(v)
}

// Elem is what a Buffer holds: bytes (encoded audio) or samples.
type Elem interface {
	byte | int16
}

// Size classes: a buffer of n elements comes from the smallest class that
// holds it. Larger buffers are not pooled.
const (
	minClassBits = 6  // 64 elements
	maxClassBits = 13 // 8192 elements
	classes      = maxClassBits - minClassBits + 1
)

// Buffer is a pooled slice with a reference count.
type Buffer[T Elem] struct {
	data  []T
	refs  atomic.Int32
	class int // index into the pools, or -1 when not pooled
}

// Recycle implements Recycler.
func (b *Buffer[T]) Recycle() {
	b.data = b.data[:0]
	b.refs.Store(0)
}

type classPools[T Elem] [classes]*Pool[*Buffer[T]]

func newClassPools[T Elem]() *classPools[T] {
	var p classPools[T]
	for i := range p {
		size := 1 << (minClassBits + i)
		p[i] = NewPool(func() *Buffer[T] { return &Buffer[T]{data: make([]T, 0, size), class: i} })
	}
	return &p
}

var (
	bytePools   = newClassPools[byte]()
	samplePools = newClassPools[int16]()
)

func poolsOf[T Elem]() *classPools[T] {
	var zero T
	switch any(zero).(type) {
	case byte:
		return any(bytePools).(*classPools[T])
	default:
		return any(samplePools).(*classPools[T])
	}
}

// class returns the size class of n elements, or -1 if n is too large.
func class(n int) int {
	if n <= 1<<minClassBits {
		return 0
	}
	c := bits.Len(uint(n-1)) - minClassBits
	if c >= classes {
		return -1
	}
	return c
}

// Get returns a buffer of n elements with one reference. Its contents are
// unspecified.
func Get[T Elem](n int) *Buffer[T] {
	c := class(n)
	var b *Buffer[T]
	if c < 0 {
		b = &Buffer[T]{data: make([]T, n), class: -1}
	} else {
		b = poolsOf[T]()[c].Get()
		b.data = b.data[:n]
	}
	b.refs.Store(1)
	return b
}

// Copy returns a buffer holding a copy of src.
func Copy[T Elem](src []T) *Buffer[T] {
	b := Get[T](len(src))
	copy(b.data, src)
	return b
}

// Data returns the contents. It is valid until the caller's Release.
func (b *Buffer[T]) Data() []T { return b.data }

// Len returns the number of elements.
func (b *Buffer[T]) Len() int { return len(b.data) }

// Resize sets the length to n, which must not exceed the capacity; it is
// for writers filling a buffer they hold alone.
func (b *Buffer[T]) Resize(n int) { b.data = b.data[:n] }

// Cap returns the capacity.
func (b *Buffer[T]) Cap() int { return cap(b.data) }

// Retain adds a reference and returns b.
func (b *Buffer[T]) Retain() *Buffer[T] {
	if b.refs.Add(1) <= 1 {
		panic("buf: retain of a released buffer")
	}
	return b
}

// Release drops a reference; the last one returns the buffer to its pool.
func (b *Buffer[T]) Release() {
	switch n := b.refs.Add(-1); {
	case n > 0:
		return
	case n < 0:
		panic("buf: release of a released buffer")
	}
	if b.class >= 0 {
		poolsOf[T]()[b.class].Put(b)
	}
}

// Shared reports whether another holder has the buffer too.
func (b *Buffer[T]) Shared() bool { return b.refs.Load() > 1 }

// Mutable returns a buffer with the same contents that only the caller
// holds: b itself if it is not shared, otherwise a copy, in which case the
// caller's reference to b is released.
func (b *Buffer[T]) Mutable() *Buffer[T] {
	if !b.Shared() {
		return b
	}
	c := Copy(b.data)
	b.Release()
	return c
}
