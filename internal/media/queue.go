package media

import (
	"sync"

	"github.com/wnnce/sipstage/pkg/buf"
)

// txItem is one entry of the uplink queue: audio, a marker, or both
// (a played asset reports play_done when its audio is consumed).
type txItem struct {
	samples []int16
	buf     *buf.Buffer[int16] // behind samples for uplink audio; nil for assets
	off     int
	mark    string // fires when playback reaches this item
	asset   string // play_done fires when samples are consumed
	loop    bool   // restart samples instead of finishing
	dtmf    *dtmfTone
}

// txQueue holds uplink audio waiting for the pacer. Producers are the
// consumer's frames and Play; the only reader is the pacer.
type txQueue struct {
	mu       sync.Mutex
	items    []*txItem
	hadAudio bool // last tick produced audio; used to report underruns once
}

// pushAudio queues uplink audio; the queue takes over b's reference.
func (q *txQueue) pushAudio(b *buf.Buffer[int16]) {
	it := items.Get()
	it.samples, it.buf = b.Data(), b
	q.push(it)
}

// items recycles queue items: uplink audio makes one every 20 ms.
var items = buf.NewPool(func() *txItem { return new(txItem) })

// Recycle implements buf.Recycler.
func (it *txItem) Recycle() { *it = txItem{} }

func (q *txQueue) pushMark(name string) {
	q.push(&txItem{mark: name})
}

func (q *txQueue) pushDTMF(t *dtmfTone) {
	q.push(&txItem{dtmf: t})
}

func (q *txQueue) pushAsset(id string, samples []int16, loop bool) {
	q.push(&txItem{samples: samples, asset: id, loop: loop})
}

func (q *txQueue) push(it *txItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, it)
}

func (q *txQueue) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range q.items {
		it.done()
	}
	q.items = nil
}

// shift drops the first item, keeping the backing array so pushes do not
// allocate. The queue holds a few items, so moving them is cheap.
func (q *txQueue) shift() {
	n := copy(q.items, q.items[1:])
	q.items[n] = nil
	q.items = q.items[:n]
}

// done releases what the item holds once it leaves the queue. Uplink
// audio items go back to their pool; the rest are left to the collector.
func (it *txItem) done() {
	if it.buf != nil {
		it.buf.Release()
		items.Put(it)
	}
}

// tick is what the pacer sends in one 20 ms slot.
type tick struct {
	samples  []int16  // the slot's audio, in the caller's buffer; nil when nothing was queued
	marks    []string // markers reached in this slot
	played   []string // assets finished in this slot
	underrun bool     // the queue just ran dry after audio
	// A slot of a DTMF digit: an event packet, or silence for its gap.
	dtmf    dtmfSlot
	hasDTMF bool
}

// pop fills one slot of len(dst) samples into dst. Short audio is padded
// with silence; with nothing queued, samples is nil.
func (q *txQueue) pop(dst []int16) tick {
	q.mu.Lock()
	defer q.mu.Unlock()

	n := len(dst)
	filled := 0
	var t tick
	for len(q.items) > 0 && filled < n {
		it := q.items[0]
		if it.mark != "" {
			t.marks = append(t.marks, it.mark)
			q.shift()
			continue
		}
		if it.dtmf != nil {
			if filled == 0 { // otherwise the digit starts in the next slot
				var done bool
				t.dtmf, done = it.dtmf.next()
				t.hasDTMF = true
				if done {
					q.shift()
				}
			}
			break
		}
		take := copy(dst[filled:], it.samples[it.off:])
		filled += take
		it.off += take
		if it.off < len(it.samples) {
			continue // the slot is full; the item has more
		}
		if it.loop && len(it.samples) > 0 {
			it.off = 0
			continue
		}
		if it.asset != "" {
			t.played = append(t.played, it.asset)
		}
		it.done()
		q.shift()
	}
	for len(q.items) > 0 && q.items[0].mark != "" {
		t.marks = append(t.marks, q.items[0].mark)
		q.shift()
	}

	if filled > 0 {
		clear(dst[filled:])
		t.samples = dst
		q.hadAudio = true
		return t
	}
	if t.hasDTMF {
		return t
	}
	t.underrun = q.hadAudio
	q.hadAudio = false
	return t
}
