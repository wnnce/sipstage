package engine

import (
	"sync/atomic"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// observerQueue is the backlog of events not yet handed to the observer.
const observerQueue = 16384

// observed is one event on its way to the observer.
type observed struct {
	owner, sessionID string
	event            sipstage.Event
}

// observerFeed hands events to the observer on its own goroutine, in the
// order they were emitted. Emitting never waits for the observer: events
// arrive from the media goroutines, and a slow observer would hold up RTP.
// When the backlog is full, events are dropped and counted.
type observerFeed struct {
	observer port.Observer
	queue    chan observed
	done     chan struct{}
	dropped  atomic.Uint64
}

func newObserverFeed(o port.Observer) *observerFeed {
	f := &observerFeed{observer: o, queue: make(chan observed, observerQueue), done: make(chan struct{})}
	go f.run()
	return f
}

func (f *observerFeed) push(owner, sessionID string, e sipstage.Event) {
	select {
	case f.queue <- observed{owner: owner, sessionID: sessionID, event: e}:
	default:
		f.dropped.Add(1)
	}
}

func (f *observerFeed) run() {
	defer close(f.done)
	for o := range f.queue {
		f.observer.Observe(o.owner, o.sessionID, o.event)
	}
}

// close delivers what is queued and stops. Nothing may push afterwards.
func (f *observerFeed) close() {
	close(f.queue)
	<-f.done
}
