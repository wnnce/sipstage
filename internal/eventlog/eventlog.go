// Package eventlog is an ordered, bounded event log with sequence numbers.
// Appending never blocks; subscribers that fall behind get an EventsGap.
package eventlog

import (
	"context"
	"iter"
	"sync"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Log keeps the most recent events in a ring buffer. Events are shared
// between subscribers and must not be modified after Append.
type Log struct {
	mu     sync.Mutex
	ring   []sipstage.Event
	last   uint64        // seq of the newest event; seqs start at 1
	wake   chan struct{} // lazily created only while at least one subscriber waits
	closed bool
}

// New returns a log keeping the last size events.
func New(size int) *Log {
	return &Log{ring: make([]sipstage.Event, size)}
}

// Append stores e and returns false once the log is closed. An event that
// already carries a sequence number above the last one keeps it (a client
// mirroring the platform's log); otherwise the next number is assigned.
func (l *Log) Append(e sipstage.Event) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	if seq := e.Header().Seq; seq > l.last {
		l.last = seq
	} else {
		l.last++
		e.Header().Seq = l.last
	}
	l.ring[l.index(l.last)] = e
	if l.wake != nil {
		close(l.wake)
		l.wake = nil
	}
	return true
}

// Close wakes every subscriber; they drain what is left and stop.
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		if l.wake != nil {
			close(l.wake)
			l.wake = nil
		}
	}
}

// read returns the events after seq `after`, preceded by a gap event when
// some of them were already overwritten. A wake channel is only allocated
// when there are no events to return and the log is still open.
func (l *Log) read(after uint64) (events []sipstage.Event, wake <-chan struct{}, closed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldest := uint64(1)
	if l.last >= uint64(len(l.ring)) {
		oldest = l.last - uint64(len(l.ring)) + 1
	}
	if after+1 < oldest {
		events = append(events, &sipstage.EventsGap{
			EventHeader: sipstage.EventHeader{Seq: oldest - 1},
			From:        after + 1,
			To:          oldest - 1,
		})
		after = oldest - 1
	}
	for seq := after + 1; seq <= l.last; seq++ {
		// Mirrored logs may skip numbers; their slots hold older events.
		if e := l.ring[l.index(seq)]; e != nil && e.Header().Seq == seq {
			events = append(events, e)
		}
	}
	if len(events) == 0 && !l.closed {
		if l.wake == nil {
			l.wake = make(chan struct{})
		}
		wake = l.wake
	}
	return events, wake, l.closed
}

func (l *Log) index(seq uint64) int {
	return int((seq - 1) % uint64(len(l.ring))) //nolint:gosec // G115: result is below len(ring)
}

// Subscribe yields events after `after` until ctx is done or the log closes.
func (l *Log) Subscribe(ctx context.Context, after uint64) iter.Seq[sipstage.Event] {
	return func(yield func(sipstage.Event) bool) {
		for {
			events, wake, closed := l.read(after)
			for _, e := range events {
				if !yield(e) {
					return
				}
				after = e.Header().Seq
			}
			if len(events) > 0 {
				continue
			}
			if closed {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
		}
	}
}
