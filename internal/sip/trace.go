package sip

import (
	"bytes"
	"iter"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// sipgo exposes raw messages only through a process-wide tracer. traceRouter
// is that tracer: it hands each message to the dialogs registered under its
// Call-ID whose SIP stack owns the socket the message went through. Another
// stack in the process, such as a test caller, sees the same Call-ID on its
// own sockets and is ignored.
type traceRouter struct {
	mu      sync.RWMutex
	dialogs map[string][]traceSub // by Call-ID
	// subs counts registrations, so messages are not even parsed while no
	// dialog is traced.
	subs atomic.Int64
}

// socketOwner reports whether a socket belongs to one SIP stack. transport
// is as sipgo reports it ("UDP", or "TCP" for both TCP and TLS).
type socketOwner interface {
	ownsSocket(transport, laddr, raddr string) bool
}

// traceSub is one dialog listening for its messages. Both legs of a call
// the platform places to itself register under the same Call-ID.
type traceSub struct {
	owner socketOwner
	buf   *traceBuffer
}

var traces = &traceRouter{dialogs: make(map[string][]traceSub)}

// sipgo reads these globals without synchronisation from every transport
// goroutine, so they are set before any goroutine can exist. Messages of
// dialogs that are not registered here are ignored.
func init() {
	sip.SIPDebugTracer(traces)
	sip.SIPDebug = true
}

// register routes the messages of callID to b until unregister is called;
// b.Trace(nil) unregisters too. unregister may be called more than once.
func (r *traceRouter) register(callID string, owner socketOwner, b *traceBuffer) (unregister func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dialogs[callID] = append(r.dialogs[callID], traceSub{owner: owner, buf: b})
	r.subs.Add(1)
	unregister = sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.subs.Add(-1)
		rest := slices.DeleteFunc(r.dialogs[callID], func(s traceSub) bool { return s.buf == b })
		if len(rest) == 0 {
			delete(r.dialogs, callID)
		} else {
			r.dialogs[callID] = rest
		}
	})
	b.setStop(unregister)
	return unregister
}

// SIPTraceRead implements sip.SIPTracer.
func (r *traceRouter) SIPTraceRead(transport, laddr, raddr string, msg []byte) {
	r.route("rx", transport, laddr, raddr, msg)
}

// SIPTraceWrite implements sip.SIPTracer.
func (r *traceRouter) SIPTraceWrite(transport, laddr, raddr string, msg []byte) {
	r.route("tx", transport, laddr, raddr, msg)
}

// route delivers data to the dialogs it belongs to. Over UDP data is one
// datagram; over TCP and TLS it is whatever one read returned, which may hold
// several messages.
func (r *traceRouter) route(dir, transport, laddr, raddr string, data []byte) {
	if r.subs.Load() == 0 {
		return
	}
	for msg := range sipMessages(data) {
		id := rawCallID(msg)
		if id == "" {
			continue
		}
		r.mu.RLock()
		subs := slices.Clone(r.dialogs[id])
		r.mu.RUnlock()
		for _, s := range subs {
			if s.owner.ownsSocket(transport, laddr, raddr) {
				s.buf.record(dir, raddr, string(msg)) // copies: sipgo reuses the buffer
			}
		}
	}
}

// sipMessages splits data into messages using Content-Length, skipping the
// blank-line keepalives of stream transports. Tracing is best effort: a
// message split across two reads yields two fragments, and only the one with
// the headers is traced.
func sipMessages(data []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for {
			data = bytes.TrimLeft(data, "\r\n")
			if len(data) == 0 {
				return
			}
			n := len(data)
			if end := bytes.Index(data, []byte("\r\n\r\n")); end >= 0 {
				n = min(end+4+rawContentLength(data[:end]), len(data))
			}
			if !yield(data[:n]) {
				return
			}
			data = data[n:]
		}
	}
}

// maxTraceBacklog bounds messages buffered before a trace sink is attached.
const maxTraceBacklog = 32

// traceBuffer holds a dialog's raw messages until a sink is attached, then
// forwards them. Dialog and OutDialog embed it.
type traceBuffer struct {
	transport string // the dialog's transport, reported with each message

	traceMu sync.Mutex
	sink    func(sipstage.SIPMessage)
	backlog []sipstage.SIPMessage
	stopped bool   // Trace(nil): nothing is kept any more
	stop    func() // unregisters from the router
}

// Trace implements port.Dialog.Trace. A nil sink stops tracing: the dialog
// leaves the router and what was buffered is dropped.
func (b *traceBuffer) Trace(sink func(sipstage.SIPMessage)) {
	b.traceMu.Lock()
	defer b.traceMu.Unlock()
	if sink == nil {
		b.stopped, b.backlog, b.sink = true, nil, nil
		if b.stop != nil {
			b.stop()
		}
		return
	}
	for _, m := range b.backlog {
		sink(m)
	}
	b.backlog = nil
	b.sink = sink
}

func (b *traceBuffer) setStop(stop func()) {
	b.traceMu.Lock()
	defer b.traceMu.Unlock()
	b.stop = stop
}

func (b *traceBuffer) record(dir, remote, msg string) {
	m := sipstage.SIPMessage{Direction: dir, Transport: b.transport, Remote: remote, Message: msg}
	b.traceMu.Lock()
	defer b.traceMu.Unlock()
	if b.stopped {
		return
	}
	if b.sink != nil {
		b.sink(m)
		return
	}
	if len(b.backlog) < maxTraceBacklog {
		b.backlog = append(b.backlog, m)
	}
}

// rawCallID finds the Call-ID (or compact "i") header in a raw message
// without parsing the whole message.
func rawCallID(msg []byte) string {
	return rawHeader(msg, "Call-ID", "i")
}

// rawContentLength returns the Content-Length (or compact "l") header, or 0.
func rawContentLength(headers []byte) int {
	n, err := strconv.Atoi(rawHeader(headers, "Content-Length", "l"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// rawHeader returns the first value of a header given by its long and
// compact names, looking only at the header section.
func rawHeader(msg []byte, name, compact string) string {
	for len(msg) > 0 {
		line := msg
		if i := bytes.IndexByte(msg, '\n'); i >= 0 {
			line, msg = msg[:i], msg[i+1:]
		} else {
			msg = nil
		}
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 {
			return "" // end of headers
		}
		key, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		key = bytes.TrimSpace(key)
		if bytes.EqualFold(key, []byte(name)) || bytes.EqualFold(key, []byte(compact)) {
			return string(bytes.TrimSpace(value))
		}
	}
	return ""
}
