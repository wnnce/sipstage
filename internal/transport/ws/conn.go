package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxzan/gws"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// conn is one WebSocket connection. Its lifetime is its ctx, cancelled when
// the socket closes. Commands run one at a time on the command loop so they
// keep their order; uplink audio bypasses it.
type conn struct {
	gws.BuiltinEventHandler

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	h         *Handler
	principal engine.Principal
	socket    *gws.Conn
	commands  chan protocol.Command
	session   atomic.Pointer[Session] // set once by open or resume; see current
	dropped   atomic.Uint64           // uplink frames without a call to carry them

	mu      sync.Mutex
	pumping map[string]bool // calls whose downlink audio is being sent
}

func newConn(h *Handler, p engine.Principal, remote string) *conn {
	// The request ctx ends with the HTTP handler, so the connection gets its own.
	ctx, cancel := context.WithCancel(context.Background())
	ctx = logging.WithAttrs(ctx, slog.String("owner", p.Name), slog.String("remote", remote))
	return &conn{
		ctx: ctx, cancel: cancel, h: h, principal: p,
		commands: make(chan protocol.Command, commandQueue),
		pumping:  make(map[string]bool),
	}
}

// OnOpen implements gws.Event.
func (c *conn) OnOpen(socket *gws.Conn) {
	c.socket = socket
	c.h.connections.Add(1)
	c.h.log.InfoContext(c.ctx, "websocket connected")
	c.alive()
	c.wg.Go(c.commandLoop)
	c.wg.Go(c.keepalive)
}

// keepalive pings the client so a dead peer or a silently dropped TCP
// connection is noticed: the client's pong extends the read deadline.
func (c *conn) keepalive() {
	t := time.NewTicker(c.h.timeouts.ping)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			_ = c.socket.SetWriteDeadline(time.Now().Add(c.h.timeouts.write))
			_ = c.socket.WritePing(nil)
		}
	}
}

// alive extends the read deadline; any frame from the client counts.
func (c *conn) alive() {
	_ = c.socket.SetReadDeadline(time.Now().Add(c.h.timeouts.read))
}

// drop closes the network connection without a close handshake; OnClose
// follows.
func (c *conn) drop() {
	if c.socket != nil {
		_ = c.socket.NetConn().Close()
	}
}

// OnPong implements gws.Event.
func (c *conn) OnPong(*gws.Conn, []byte) { c.alive() }

// OnClose implements gws.Event.
func (c *conn) OnClose(_ *gws.Conn, err error) {
	c.cancel()
	c.h.connections.Add(-1)
	c.h.log.InfoContext(c.ctx, "websocket closed", "reason", err, "uplink_dropped", c.dropped.Load())
	go func() {
		c.wg.Wait()
		if s := c.current(); s != nil {
			c.h.release(s, c)
		}
	}()
}

// OnPing implements gws.Event.
func (c *conn) OnPing(socket *gws.Conn, payload []byte) {
	c.alive()
	_ = socket.SetWriteDeadline(time.Now().Add(c.h.timeouts.write))
	_ = socket.WritePong(payload)
}

// OnMessage implements gws.Event. It runs on the read loop: audio is handled
// inline, commands are decoded (copied) and queued.
func (c *conn) OnMessage(_ *gws.Conn, msg *gws.Message) {
	defer func() { _ = msg.Close() }()
	c.alive()
	if msg.Opcode != gws.OpcodeBinary {
		c.write(protocol.ErrorFrame("", fmt.Errorf("ws: binary frames only: %w", sipstage.ErrInvalidArgument)))
		return
	}
	f, err := protocol.Decode(msg.Bytes())
	if err != nil {
		c.write(protocol.ErrorFrame("", fmt.Errorf("ws: %w: %w", sipstage.ErrInvalidArgument, err)))
		return
	}
	switch f.Type {
	case protocol.TypeAudio:
		c.uplink(f.Payload)
	case protocol.TypeCommand:
		var cmd protocol.Command
		if err := json.Unmarshal(f.Payload, &cmd); err != nil {
			c.write(protocol.ErrorFrame("", fmt.Errorf("ws: decode command: %w: %w", sipstage.ErrInvalidArgument, err)))
			return
		}
		select {
		case c.commands <- cmd:
		default:
			c.write(protocol.ErrorFrame(cmd.ID, fmt.Errorf("ws: too many pending commands: %w", sipstage.ErrInvalidState)))
		}
	default:
		c.write(protocol.ErrorFrame("", fmt.Errorf("ws: unexpected frame type %d: %w", f.Type, sipstage.ErrInvalidArgument)))
	}
}

// current returns the attached session, or nil before session.open.
func (c *conn) current() Session {
	if p := c.session.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *conn) uplink(payload []byte) {
	s := c.current()
	if s == nil {
		c.dropped.Add(1)
		return
	}
	call, ok := s.MediaCall()
	if !ok {
		c.dropped.Add(1)
		return
	}
	frame, err := protocol.DecodeAudio(payload)
	if err == nil {
		err = call.SendAudio(c.ctx, frame)
	}
	if err != nil && !errors.Is(err, sipstage.ErrCallEnded) {
		c.write(protocol.ErrorFrame("", err))
	}
}

func (c *conn) commandLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case cmd := <-c.commands:
			result, err := c.execute(cmd)
			if err != nil {
				c.h.log.InfoContext(c.ctx, "command failed", "command", cmd.Type, "id", cmd.ID, "call_id", cmd.CallID, "err", err)
				c.write(protocol.ErrorFrame(cmd.ID, err))
				continue
			}
			c.h.log.DebugContext(c.ctx, "command done", "command", cmd.Type, "id", cmd.ID, "call_id", cmd.CallID)
			ack, err := protocol.AckFrame(cmd.ID, result)
			if err != nil {
				c.write(protocol.ErrorFrame(cmd.ID, err))
				continue
			}
			c.write(ack)
			if cmd.Type == protocol.CmdSessionClose {
				// Acknowledge first: closing ends the event stream, which closes the socket.
				_ = c.current().Close()
			}
		}
	}
}

// attach binds s to this connection and starts streaming its events.
func (c *conn) attach(s Session, afterSeq uint64) {
	c.h.bind(s, c)
	c.session.Store(&s)
	c.wg.Go(func() { c.pumpEvents(s, afterSeq) })
	if call, ok := s.MediaCall(); ok {
		c.startAudio(call)
	}
}

// pumpEvents forwards session events. When a call is answered its audio
// pump starts; when the session ends the connection is closed.
func (c *conn) pumpEvents(s Session, afterSeq uint64) {
	for e := range s.Events(c.ctx, afterSeq) {
		f, err := protocol.EventFrame(e)
		if err != nil {
			c.h.log.ErrorContext(c.ctx, "encode event failed", "kind", e.Kind(), "err", err)
			continue
		}
		c.write(f)
		if e.Kind() == sipstage.KindCallAnswered {
			if call, ok := s.Call(e.Header().CallID); ok {
				c.startAudio(call)
			}
		}
	}
	if c.ctx.Err() == nil {
		c.h.log.InfoContext(c.ctx, "session ended, closing websocket", "session_id", s.ID())
		_ = c.socket.WriteClose(1000, []byte("session closed"))
	}
}

// pumpAudio forwards the downlink audio of one call until it ends.
// startAudio sends the downlink audio of call unless it is already being
// sent: on resume the call can be both the session's media call and the
// subject of a replayed call.answered, and two readers of one channel would
// split and reorder its frames.
func (c *conn) startAudio(call sipstage.Call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pumping[call.ID()] {
		return
	}
	c.pumping[call.ID()] = true
	c.wg.Go(func() {
		c.pumpAudio(call)
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.pumping, call.ID())
	})
}

func (c *conn) pumpAudio(call sipstage.Call) {
	frames := call.Audio()
	for {
		select {
		case <-c.ctx.Done():
			return
		case f, ok := <-frames:
			if !ok {
				return
			}
			c.writeAudio(f)
		}
	}
}

// writeAudio sends a downlink frame without copying its data, then
// releases it: gws has written the bytes when Writev returns.
func (c *conn) writeAudio(f sipstage.AudioFrame) {
	defer f.Release()
	prefix, err := protocol.AudioPrefix(f)
	if err != nil {
		return
	}
	_ = c.socket.SetWriteDeadline(time.Now().Add(c.h.timeouts.write))
	if err := c.socket.Writev(gws.OpcodeBinary, prefix[:], f.Data); err != nil && c.ctx.Err() == nil {
		c.h.log.DebugContext(c.ctx, "websocket write failed", "err", err)
	}
}

// write sends one frame. A client that stops reading makes it time out,
// and gws closes the connection on a write error.
func (c *conn) write(f protocol.Frame) {
	_ = c.socket.SetWriteDeadline(time.Now().Add(c.h.timeouts.write))
	if err := c.socket.Writev(gws.OpcodeBinary, f.Header(), f.Payload); err != nil && c.ctx.Err() == nil {
		c.h.log.DebugContext(c.ctx, "websocket write failed", "err", err)
	}
}
