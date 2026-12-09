// Package store keeps data that outlives a call: call history, recordings
// and uploaded audio assets. History lives in memory; recordings and assets
// are files with a JSON sidecar so they survive restarts.
package store

import (
	"slices"
	"sync"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// maxEventsPerCall bounds the history of one call; later events are counted
// but not kept.
const maxEventsPerCall = 10000

// CallRecord summarises one call.
type CallRecord struct {
	ID         string            `json:"id"`
	SessionID  string            `json:"session_id"`
	Owner      string            `json:"owner"`
	Info       sipstage.CallInfo `json:"info"`
	StartedAt  time.Time         `json:"started_at"`
	AnsweredAt time.Time         `json:"answered_at,omitzero"`
	EndedAt    time.Time         `json:"ended_at,omitzero"`
	Codec      string            `json:"codec,omitempty"`
	Cause      string            `json:"cause,omitempty"`
	Code       int               `json:"code,omitempty"`
	Duration   time.Duration     `json:"duration_ns"`
	Stats      sipstage.RTPStats `json:"stats"`
	// EventsDropped counts events beyond the per-call limit.
	EventsDropped int `json:"events_dropped,omitempty"`
}

type callEntry struct {
	record CallRecord
	events []sipstage.Event
}

// History records calls from the event stream. It implements port.Observer.
type History struct {
	retention time.Duration

	mu    sync.Mutex
	calls map[string]*callEntry
}

// NewHistory keeps ended calls for retention.
func NewHistory(retention time.Duration) *History {
	return &History{retention: retention, calls: make(map[string]*callEntry)}
}

// Observe implements port.Observer.
func (h *History) Observe(owner, sessionID string, e sipstage.Event) {
	callID := e.Header().CallID
	if callID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	c := h.calls[callID]
	if info, first := firstCallEvent(e); first && c == nil {
		c = &callEntry{record: CallRecord{
			ID: callID, SessionID: sessionID, Owner: owner, Info: info, StartedAt: time.Now(),
		}}
		h.calls[callID] = c
	}
	if c == nil {
		return
	}
	if len(c.events) < maxEventsPerCall {
		c.events = append(c.events, e)
	} else {
		c.record.EventsDropped++
	}

	switch ev := e.(type) {
	case *sipstage.CallAnswered:
		c.record.AnsweredAt = time.Now()
		c.record.Codec = ev.Codec
	case *sipstage.CallEnded:
		c.record.EndedAt = time.Now()
		c.record.Cause = ev.Cause
		c.record.Code = ev.Code
		c.record.Duration = ev.Duration
		c.record.Stats = ev.Stats
	}
}

// firstCallEvent reports whether e starts a call: call.incoming for calls
// the platform receives, call.dialing for calls it places.
func firstCallEvent(e sipstage.Event) (sipstage.CallInfo, bool) {
	switch ev := e.(type) {
	case *sipstage.CallIncoming:
		return ev.CallInfo, true
	case *sipstage.CallDialing:
		return ev.CallInfo, true
	}
	return sipstage.CallInfo{}, false
}

// CallFilter narrows List.
type CallFilter struct {
	Owner  string
	Number string
	Limit  int
}

// List returns the owner's calls, newest first.
func (h *History) List(f CallFilter) []CallRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []CallRecord
	for _, c := range h.calls {
		if c.record.Owner != f.Owner || (f.Number != "" && c.record.Info.Number != f.Number) {
			continue
		}
		out = append(out, c.record)
	}
	slices.SortFunc(out, func(a, b CallRecord) int { return b.StartedAt.Compare(a.StartedAt) })
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out
}

// Get returns one call of owner with its events.
func (h *History) Get(owner, id string) (CallRecord, []sipstage.Event, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.calls[id]
	if !ok || c.record.Owner != owner {
		return CallRecord{}, nil, false
	}
	return c.record, slices.Clone(c.events), true
}

// Sweep forgets calls that ended before the retention window.
func (h *History) Sweep() int {
	cutoff := time.Now().Add(-h.retention)
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for id, c := range h.calls {
		if !c.record.EndedAt.IsZero() && c.record.EndedAt.Before(cutoff) {
			delete(h.calls, id)
			n++
		}
	}
	return n
}

// Len returns the number of calls kept.
func (h *History) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}
