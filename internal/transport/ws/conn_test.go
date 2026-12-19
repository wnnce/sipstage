package ws

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lxzan/gws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// msgClient is a gws client that decodes every server message with codec.
type msgClient struct {
	gws.BuiltinEventHandler
	socket *gws.Conn
	codec  protocol.Codec
	msgs   chan protocol.ServerMessage
	pongs  chan string
}

func (c *msgClient) OnMessage(_ *gws.Conn, msg *gws.Message) {
	defer func() { _ = msg.Close() }()
	op := protocol.OpcodeBinary
	if msg.Opcode == gws.OpcodeText {
		op = protocol.OpcodeText
	}
	m, err := c.codec.DecodeServer(op, append([]byte(nil), msg.Bytes()...))
	if err == nil {
		c.msgs <- m
	}
}

func (c *msgClient) OnPong(_ *gws.Conn, payload []byte) { c.pongs <- string(payload) }

func dialCodec(t *testing.T, platform Platform, codec protocol.Codec) *msgClient {
	t.Helper()
	h := New(platform, func(*http.Request) (engine.Principal, bool) { return engine.Principal{Name: "p"}, true }, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := &msgClient{codec: codec, msgs: make(chan protocol.ServerMessage, 8), pongs: make(chan string, 1)}
	socket, resp, err := gws.NewClient(c, &gws.ClientOption{
		Addr:          "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws",
		RequestHeader: http.Header{"Sec-WebSocket-Protocol": {codec.Subprotocol()}},
	})
	require.NoError(t, err)
	_ = resp.Body.Close()
	c.socket = socket
	go socket.ReadLoop()
	t.Cleanup(func() { _ = socket.NetConn().Close() })
	return c
}

// nextError waits for an error message.
func (c *msgClient) nextError(t *testing.T) protocol.ErrorMessage {
	t.Helper()
	select {
	case m := <-c.msgs:
		e, ok := m.(protocol.ErrorMessage)
		require.True(t, ok, "expected error message, got %T", m)
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("no error message")
		return protocol.ErrorMessage{}
	}
}

type bufWriter struct {
	op   gws.Opcode
	data []byte
}

func (w *bufWriter) Write(p protocol.Packet) error {
	w.op = gws.OpcodeBinary
	if p.Op == protocol.OpcodeText {
		w.op = gws.OpcodeText
	}
	w.data = append(append(w.data[:0], p.Head[:p.HeadLen]...), p.Body...)
	return nil
}

func encodeCommand(t *testing.T, codec protocol.Codec, cmd protocol.Command) (gws.Opcode, []byte) {
	t.Helper()
	var w bufWriter
	require.NoError(t, codec.WriteCommand(&w, cmd))
	return w.op, w.data
}

// Malformed input gets an error frame and the connection stays usable.
func TestProtocolErrors(t *testing.T) {
	bin := protocol.NewBinaryV1()
	js := protocol.NewJSONV1()
	for _, tc := range []struct {
		name   string
		codec  protocol.Codec
		opcode gws.Opcode
		data   func(t *testing.T) []byte
		id     string
		code   string
	}{
		{
			name: "binary codec rejects text frame", codec: bin, opcode: gws.OpcodeText,
			data: func(*testing.T) []byte { return []byte(`{"type":"session.open"}`) },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "json codec rejects binary frame", codec: js, opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte { return []byte("SP\x02\x01\x00\x00\x00\x00") },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "bad magic", codec: bin, opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte { return []byte("XX\x02\x01\x00\x00\x00\x00") },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "command that is not json", codec: bin, opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte { return []byte("SP\x02\x01\x00\x00\x00\x01{") },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "frame type the client may not send", codec: bin, opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte { return []byte("SP\x03\x01\x00\x00\x00\x02{}") },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "command before session.open (binary)", codec: bin, opcode: gws.OpcodeBinary,
			data: func(t *testing.T) []byte {
				_, b := encodeCommand(t, bin, &protocol.ReserveNumberCmd{CommandHeader: protocol.CommandHeader{ID: "c1"}})
				return b
			},
			id: "c1", code: sipstage.ErrInvalidState.Code,
		},
		{
			name: "command before session.open (json)", codec: js, opcode: gws.OpcodeText,
			data: func(t *testing.T) []byte {
				_, b := encodeCommand(t, js, &protocol.ReserveNumberCmd{CommandHeader: protocol.CommandHeader{ID: "c1j"}})
				return b
			},
			id: "c1j", code: sipstage.ErrInvalidState.Code,
		},
		{
			name: "session.open the platform refuses", codec: bin, opcode: gws.OpcodeBinary,
			data: func(t *testing.T) []byte {
				_, b := encodeCommand(t, bin, &protocol.OpenSessionCmd{CommandHeader: protocol.CommandHeader{ID: "c2"}})
				return b
			},
			id: "c2", code: sipstage.ErrInternal.Code,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dialCodec(t, fakePlatform{}, tc.codec)
			require.NoError(t, c.socket.WriteMessage(tc.opcode, tc.data(t)))
			e := c.nextError(t)
			assert.Equal(t, tc.id, e.ID)
			assert.Equal(t, tc.code, e.Code)

			require.NoError(t, c.socket.WritePing([]byte("still there")))
			select {
			case got := <-c.pongs:
				assert.Equal(t, "still there", got, "the connection is still served")
			case <-time.After(2 * time.Second):
				t.Fatal("no pong after the error")
			}
		})
	}
}

// Uplink audio without a session or a call with media is dropped and
// counted, not answered: the client streams it in real time.
func TestUplinkWithoutCallIsDropped(t *testing.T) {
	c := newConn(New(nil, nil, slog.New(slog.DiscardHandler)), engine.Principal{Name: "p"}, protocol.NewBinaryV1(), "test")
	t.Cleanup(c.cancel)
	f := sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: make([]byte, 320)}

	c.uplink(f)
	assert.Equal(t, uint64(1), c.dropped.Load(), "no session")

	var s Session = idleSession{doneSession{fakeSession{owner: "p"}}}
	c.session.Store(&s)
	c.uplink(f)
	assert.Equal(t, uint64(2), c.dropped.Load(), "no call has media")
}

// idleSession is an attached session without calls or events.
type idleSession struct{ doneSession }

func (idleSession) Call(string) (sipstage.Call, bool) { return nil, false }

type unknownCmd struct{ protocol.CommandHeader }

func (*unknownCmd) CommandName() string { return "call.teleport" }

func TestCallResolution(t *testing.T) {
	c := newConn(New(nil, nil, slog.New(slog.DiscardHandler)), engine.Principal{Name: "p"}, protocol.NewBinaryV1(), "test")
	t.Cleanup(c.cancel)
	s := idleSession{doneSession{fakeSession{owner: "p"}}}

	t.Run("no call id and no media call", func(t *testing.T) {
		_, err := c.call(s, "")
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	})
	t.Run("unknown call", func(t *testing.T) {
		_, err := c.call(s, "c_missing")
		assert.ErrorIs(t, err, sipstage.ErrNotFound)
	})
	t.Run("unknown command", func(t *testing.T) {
		_, err := callCommand(c, nil, &unknownCmd{})
		assert.ErrorIs(t, err, protocol.ErrUnknownCommand)
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	})
}
