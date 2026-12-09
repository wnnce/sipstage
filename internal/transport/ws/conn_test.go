package ws

import (
	"encoding/json"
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

// frameClient is a gws client that hands every frame it receives to frames
// and signals pongs.
type frameClient struct {
	gws.BuiltinEventHandler
	socket *gws.Conn
	frames chan protocol.Frame
	pongs  chan string
}

func (c *frameClient) OnMessage(_ *gws.Conn, msg *gws.Message) {
	defer func() { _ = msg.Close() }()
	f, err := protocol.Decode(append([]byte(nil), msg.Bytes()...))
	if err == nil {
		c.frames <- f
	}
}

func (c *frameClient) OnPong(_ *gws.Conn, payload []byte) { c.pongs <- string(payload) }

func dialFrames(t *testing.T, platform Platform) *frameClient {
	t.Helper()
	h := New(platform, func(*http.Request) (engine.Principal, bool) { return engine.Principal{Name: "p"}, true }, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := &frameClient{frames: make(chan protocol.Frame, 8), pongs: make(chan string, 1)}
	socket, resp, err := gws.NewClient(c, &gws.ClientOption{
		Addr:          "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws",
		RequestHeader: http.Header{"Sec-WebSocket-Protocol": {protocol.Subprotocol}},
	})
	require.NoError(t, err)
	_ = resp.Body.Close()
	c.socket = socket
	go socket.ReadLoop()
	t.Cleanup(func() { _ = socket.NetConn().Close() })
	return c
}

// nextError waits for an error frame.
func (c *frameClient) nextError(t *testing.T) protocol.Error {
	t.Helper()
	select {
	case f := <-c.frames:
		require.Equal(t, protocol.TypeError, f.Type, "payload %s", f.Payload)
		var e protocol.Error
		require.NoError(t, json.Unmarshal(f.Payload, &e))
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("no error frame")
		return protocol.Error{}
	}
}

func command(t *testing.T, cmd protocol.Command) []byte {
	t.Helper()
	f, err := protocol.JSONFrame(protocol.TypeCommand, cmd)
	require.NoError(t, err)
	return f.Marshal()
}

// Malformed input gets an error frame and the connection stays usable.
func TestProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opcode gws.Opcode
		data   func(t *testing.T) []byte
		id     string
		code   string
	}{
		{
			name: "text frame", opcode: gws.OpcodeText,
			data: func(*testing.T) []byte { return []byte(`{"type":"session.open"}`) },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "bad magic", opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte { return []byte("XX\x02\x01\x00\x00\x00\x00") },
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "command that is not json", opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte {
				return protocol.Frame{Type: protocol.TypeCommand, Encoding: protocol.EncodingJSON, Payload: []byte("{")}.Marshal()
			},
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "frame type the client may not send", opcode: gws.OpcodeBinary,
			data: func(*testing.T) []byte {
				return protocol.Frame{Type: protocol.TypeEvent, Encoding: protocol.EncodingJSON, Payload: []byte("{}")}.Marshal()
			},
			code: sipstage.ErrInvalidArgument.Code,
		},
		{
			name: "command before session.open", opcode: gws.OpcodeBinary,
			data: func(t *testing.T) []byte {
				return command(t, protocol.Command{ID: "c1", Type: protocol.CmdNumberReserve})
			},
			id: "c1", code: sipstage.ErrInvalidState.Code,
		},
		{
			name: "session.open the platform refuses", opcode: gws.OpcodeBinary,
			data: func(t *testing.T) []byte {
				return command(t, protocol.Command{ID: "c2", Type: protocol.CmdSessionOpen})
			},
			id: "c2", code: sipstage.ErrInternal.Code,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dialFrames(t, fakePlatform{})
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
	c := newConn(New(nil, nil, slog.New(slog.DiscardHandler)), engine.Principal{Name: "p"}, "test")
	t.Cleanup(c.cancel)
	f, err := protocol.AudioFrame(sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: make([]byte, 320)})
	require.NoError(t, err)

	c.uplink(f.Payload)
	assert.Equal(t, uint64(1), c.dropped.Load(), "no session")

	var s Session = idleSession{doneSession{fakeSession{owner: "p"}}}
	c.session.Store(&s)
	c.uplink(f.Payload)
	assert.Equal(t, uint64(2), c.dropped.Load(), "no call has media")
}

// idleSession is an attached session without calls or events.
type idleSession struct{ doneSession }

func (idleSession) Call(string) (sipstage.Call, bool) { return nil, false }

func TestCallResolution(t *testing.T) {
	c := newConn(New(nil, nil, slog.New(slog.DiscardHandler)), engine.Principal{Name: "p"}, "test")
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
		err := callCommand(c, nil, protocol.Command{Type: "call.teleport"})
		assert.ErrorIs(t, err, protocol.ErrUnknownCommand)
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	})
}
