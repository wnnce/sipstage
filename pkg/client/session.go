package client

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxzan/gws"

	"github.com/wnnce/sipstage/internal/eventlog"
	"github.com/wnnce/sipstage/pkg/buf"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const (
	// eventBuffer is the client-side event ring size.
	eventBuffer = 4096
	// frameBuffer is the downlink queue of a call (1 s of audio).
	frameBuffer = 50
	// closeTimeout bounds Close waiting for the platform to end the session.
	closeTimeout = 10 * time.Second
	// readTimeout notices a dead platform: it pings every 20 s, and any
	// frame or ping from it extends the deadline.
	readTimeout = 60 * time.Second
	// The pause between reconnection attempts grows up to maxBackoff.
	minBackoff = 100 * time.Millisecond
	maxBackoff = 2 * time.Second
)

// ErrDisconnected is returned by commands sent while the connection is down
// and the session is being resumed.
var ErrDisconnected = errors.New("client: disconnected, resuming the session")

type reply struct {
	ack protocol.AckMessage
	err error
}

// session is a remote session. It lasts as long as its connection, or,
// with a DetachTimeout and reconnection on, until a dropped connection
// cannot be resumed within that timeout.
type session struct {
	gws.BuiltinEventHandler

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	log    *slog.Logger
	client *Client
	codec  protocol.Codec

	conn     atomic.Pointer[gws.Conn] // nil while reconnecting
	id       string
	detach   time.Duration // how long the platform keeps the session without a connection
	nextID   atomic.Uint64
	events   *eventlog.Log
	lastSeq  atomic.Uint64 // the newest event received, for resume
	closing  atomic.Bool   // Close was called: a dropped connection ends the session
	teardown sync.Once

	mu        sync.Mutex
	pending   map[string]chan reply
	calls     map[string]*call
	mediaCall atomic.Pointer[call]
}

var _ sipstage.Session = (*session)(nil)

func newSession(c *Client) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		log:     c.log,
		client:  c,
		codec:   c.proto(),
		events:  eventlog.New(eventBuffer),
		pending: make(map[string]chan reply),
		calls:   make(map[string]*call),
	}
}

// ID implements sipstage.Session.
func (s *session) ID() string { return s.id }

// Done implements sipstage.Session.
func (s *session) Done() <-chan struct{} { return s.done }

// Reserve implements sipstage.Session.
func (s *session) Reserve(ctx context.Context, req sipstage.ReserveRequest) (sipstage.Reservation, error) {
	var r sipstage.Reservation
	ack, err := s.do(ctx, &protocol.ReserveNumberCmd{Request: req})
	if err == nil {
		err = ack.DecodeResult(&r)
	}
	return r, err
}

// Release implements sipstage.Session.
func (s *session) Release(ctx context.Context, number string) error {
	_, err := s.do(ctx, &protocol.ReleaseNumberCmd{Number: number})
	return err
}

// Register implements sipstage.Session.
func (s *session) Register(ctx context.Context, req sipstage.RegisterRequest) (sipstage.Registration, error) {
	var r sipstage.Registration
	ack, err := s.do(ctx, &protocol.RegisterCmd{Request: req})
	if err == nil {
		err = ack.DecodeResult(&r)
	}
	return r, err
}

// Unregister implements sipstage.Session.
func (s *session) Unregister(ctx context.Context, id string) error {
	_, err := s.do(ctx, &protocol.UnregisterCmd{ID: id})
	return err
}

// Events implements sipstage.Session.
func (s *session) Events(ctx context.Context, afterSeq uint64) iter.Seq[sipstage.Event] {
	return s.events.Subscribe(ctx, afterSeq)
}

// Dial implements sipstage.Session.
func (s *session) Dial(ctx context.Context, req sipstage.DialRequest) (sipstage.Call, error) {
	ack, err := s.do(ctx, &protocol.DialCallCmd{Request: req})
	if err != nil {
		return nil, err
	}
	var info sipstage.CallInfo
	if err := ack.DecodeResult(&info); err != nil {
		return nil, fmt.Errorf("client: decode call info: %w", err)
	}
	return s.trackCall(info, stateDialing), nil
}

// trackCall returns the local call for info, creating it if needed: the
// ack of call.dial and the call.dialing event may arrive in either order.
func (s *session) trackCall(info sipstage.CallInfo, initial int32) *call {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.calls[info.ID]; ok {
		return c
	}
	c := newCall(s, info)
	c.state.Store(initial)
	s.calls[info.ID] = c
	return c
}

// Call implements sipstage.Session.
func (s *session) Call(id string) (sipstage.Call, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.calls[id]
	return c, ok
}

// Close implements sipstage.Session: the platform ends the session and then
// closes the connection.
func (s *session) Close() error {
	s.closing.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_, err := s.do(ctx, &protocol.CloseSessionCmd{})
	select {
	case <-s.done:
	case <-ctx.Done():
		if conn := s.conn.Load(); conn != nil {
			_ = conn.WriteClose(1000, nil)
		}
		s.end(nil) // reconnecting, or the platform did not answer
		<-s.done
	}
	if err != nil && sipstage.CodeOf(err) != sipstage.ErrSessionClosed.Code {
		return err
	}
	return nil
}

// do sends a command and waits for its ack or error.
func (s *session) do(ctx context.Context, cmd protocol.Command) (protocol.AckMessage, error) {
	id := strconv.FormatUint(s.nextID.Add(1), 10)
	cmd.SetCommandID(id)

	ch := make(chan reply, 1)
	s.mu.Lock()
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	if err := s.codec.WriteCommand(s, cmd); err != nil {
		return protocol.AckMessage{}, err
	}
	select {
	case r := <-ch:
		return r.ack, r.err
	case <-ctx.Done():
		return protocol.AckMessage{}, ctx.Err()
	case <-s.ctx.Done():
		return protocol.AckMessage{}, sipstage.ErrSessionClosed
	}
}

// Write implements protocol.Writer, sending p without copying p.Body.
func (s *session) Write(p protocol.Packet) error {
	if s.ctx.Err() != nil {
		return sipstage.ErrSessionClosed
	}
	conn := s.conn.Load()
	if conn == nil {
		return ErrDisconnected
	}
	op := gws.OpcodeBinary
	if p.Op == protocol.OpcodeText {
		op = gws.OpcodeText
	}
	var err error
	switch {
	case p.HeadLen > 0 && len(p.Body) > 0:
		err = conn.Writev(op, p.Head[:p.HeadLen], p.Body)
	case p.HeadLen > 0:
		err = conn.WriteMessage(op, p.Head[:p.HeadLen])
	default:
		err = conn.WriteMessage(op, p.Body)
	}
	if err != nil {
		return fmt.Errorf("client: write: %w", err)
	}
	return nil
}

// OnMessage implements gws.Event.
func (s *session) OnMessage(socket *gws.Conn, msg *gws.Message) {
	defer func() { _ = msg.Close() }()
	_ = socket.SetReadDeadline(time.Now().Add(readTimeout))
	op := protocol.OpcodeBinary
	if msg.Opcode == gws.OpcodeText {
		op = protocol.OpcodeText
	}
	m, err := s.codec.DecodeServer(op, msg.Bytes())
	if err != nil {
		s.log.Warn("bad message from platform", "err", err)
		return
	}
	switch v := m.(type) {
	case protocol.AudioMessage:
		s.receiveAudio(v.Frame)
	case protocol.AckMessage:
		s.resolve(v.ID, reply{ack: v})
	case protocol.EventMessage:
		s.receiveEvent(v.Event)
	case protocol.ErrorMessage:
		if v.ID == "" || !s.resolve(v.ID, reply{err: v.Err()}) {
			s.log.Warn("platform reported an error", "code", v.Code, "message", v.Message)
		}
	}
}

// OnPing implements gws.Event: the platform's ping shows it is alive.
func (s *session) OnPing(socket *gws.Conn, payload []byte) {
	_ = socket.SetReadDeadline(time.Now().Add(readTimeout))
	_ = socket.WritePong(payload)
}

// OnClose implements gws.Event. A connection the session no longer uses
// is ignored. Otherwise the session ends, unless it can be resumed.
func (s *session) OnClose(socket *gws.Conn, err error) {
	if !s.conn.CompareAndSwap(socket, nil) {
		return
	}
	s.failPending(ErrDisconnected)
	if s.closing.Load() || s.detach <= 0 || !s.client.reconnect || s.id == "" {
		s.end(err)
		return
	}
	s.log.Warn("connection lost, resuming the session", "session_id", s.id, "reason", err, "within", s.detach)
	go s.resume(time.Now().Add(s.detach))
}

// resume reconnects until the session is attached again or the platform
// has given up on it.
func (s *session) resume(deadline time.Time) {
	for backoff := minBackoff; ; backoff = min(2*backoff, maxBackoff) {
		if s.closing.Load() {
			s.end(sipstage.ErrSessionClosed)
			return
		}
		err := s.reattach(deadline)
		if err == nil {
			s.log.Info("session resumed", "session_id", s.id, "after_seq", s.lastSeq.Load())
			return
		}
		if errors.Is(err, sipstage.ErrNotFound) || time.Now().Add(backoff).After(deadline) {
			s.end(fmt.Errorf("client: resume: %w", err))
			return
		}
		s.log.Debug("resume failed, retrying", "session_id", s.id, "err", err, "in", backoff)
		time.Sleep(backoff)
	}
}

// reattach dials a new connection and resumes the session on it.
func (s *session) reattach(deadline time.Time) error {
	conn, err := s.client.dial(s)
	if err != nil {
		return err
	}
	s.conn.Store(conn)
	go conn.ReadLoop()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	ack, err := s.do(ctx, &protocol.ResumeSessionCmd{SessionID: s.id, AfterSeq: s.lastSeq.Load()})
	if err != nil {
		s.abandon(conn)
		return err
	}
	var info protocol.SessionInfo
	if err := ack.DecodeResult(&info); err == nil && info.MediaCallID != "" {
		s.adoptMediaCall(info.MediaCallID, stateAnswered)
	}
	return nil
}

// abandon closes a connection the session will not use.
func (s *session) abandon(conn *gws.Conn) {
	s.conn.CompareAndSwap(conn, nil)
	_ = conn.NetConn().Close()
}

// failPending answers the commands still waiting for a reply.
func (s *session) failPending(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, ch := range s.pending {
		select {
		case ch <- reply{err: err}:
		default:
		}
		delete(s.pending, id)
	}
}

// end finishes the session once.
func (s *session) end(reason error) {
	s.teardown.Do(func() {
		s.cancel()
		s.mu.Lock()
		calls := slices.Collect(maps.Values(s.calls))
		s.mu.Unlock()
		for _, c := range calls {
			c.end()
		}
		s.events.Close()
		s.log.Info("session ended", "session_id", s.id, "reason", reason)
		close(s.done)
	})
}

func (s *session) resolve(id string, r reply) bool {
	s.mu.Lock()
	ch, ok := s.pending[id]
	s.mu.Unlock()
	if ok {
		ch <- r
	}
	return ok
}

// receiveEvent tracks call state, then appends e to the local log.
func (s *session) receiveEvent(e sipstage.Event) {
	switch ev := e.(type) {
	case *sipstage.CallIncoming:
		s.trackCall(ev.CallInfo, stateIncoming)
	case *sipstage.CallDialing:
		s.trackCall(ev.CallInfo, stateDialing)
	case *sipstage.CallProgress:
		if c, ok := s.Call(ev.CallID); ok && ev.Code >= 180 {
			c.(*call).state.CompareAndSwap(stateDialing, stateRinging)
		}
	case *sipstage.CallEarlyMedia:
		s.adoptMediaCall(ev.CallID, stateEarly)
	case *sipstage.CallAnswered:
		s.adoptMediaCall(ev.CallID, stateAnswered)
	case *sipstage.CallEnded:
		if c, ok := s.Call(ev.CallID); ok {
			c.(*call).end()
		}
	}
	if seq := e.Header().Seq; seq > s.lastSeq.Load() {
		s.lastSeq.Store(seq)
	}
	s.events.Append(e)
}

// adoptMediaCall puts callID in state (early or answered) and makes it the
// receiver of audio frames. States only move forward: a late
// call.early_media does not undo an answer.
func (s *session) adoptMediaCall(callID string, state int32) {
	s.mu.Lock()
	c, ok := s.calls[callID]
	if !ok {
		c = newCall(s, sipstage.CallInfo{ID: callID})
		s.calls[callID] = c
	}
	s.mu.Unlock()
	for {
		cur := c.state.Load()
		if cur >= state || c.state.CompareAndSwap(cur, state) {
			break
		}
	}
	s.mediaCall.Store(c)
}

func (s *session) receiveAudio(f sipstage.AudioFrame) {
	c := s.mediaCall.Load()
	if c == nil {
		return
	}
	c.deliver(f.WithBuffer(buf.Copy(f.Data))) // the message buffer may be reused by gws
}
