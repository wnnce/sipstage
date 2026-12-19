package ws

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lxzan/gws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// The full protocol is exercised end to end by pkg/client's tests; this
// covers what the handler checks before upgrading.
func TestRejectsUnauthenticatedRequests(t *testing.T) {
	h := New(nil, func(*http.Request) (engine.Principal, bool) { return engine.Principal{}, false }, slog.New(slog.DiscardHandler))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/ws", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Zero(t, h.Connections())
}

func TestRejectsPlainHTTP(t *testing.T) {
	h := New(nil, func(*http.Request) (engine.Principal, bool) { return engine.Principal{Name: "p"}, true }, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/ws", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.GreaterOrEqual(t, resp.StatusCode, 400, "a request without an Upgrade header is refused")
	assert.Zero(t, h.Connections())
}

// fakePlatform holds sessions by ID; only lookups are exercised.
type fakePlatform struct{ sessions map[string]Session }

func (f fakePlatform) Open(context.Context, engine.Principal, sipstage.SessionOptions) (Session, error) {
	return nil, sipstage.ErrInternal
}

func (f fakePlatform) Session(id string) (Session, bool) {
	s, ok := f.sessions[id]
	return s, ok
}

type fakeSession struct {
	sipstage.Session
	owner string
}

func (s fakeSession) Owner() string                    { return s.owner }
func (s fakeSession) Options() sipstage.SessionOptions { return sipstage.SessionOptions{} }
func (s fakeSession) MediaCall() (sipstage.Call, bool) { return nil, false }

func TestResumeIsScopedToTheOwner(t *testing.T) {
	platform := fakePlatform{sessions: map[string]Session{"s_1": fakeSession{owner: "alice"}}}
	h := New(platform, nil, slog.New(slog.DiscardHandler))
	c := newConn(h, engine.Principal{Name: "mallory"}, protocol.NewBinaryV1(), "test")
	t.Cleanup(c.cancel)

	for _, id := range []string{"s_1", "s_unknown"} {
		_, err := c.resume(&protocol.ResumeSessionCmd{SessionID: id})
		require.ErrorIs(t, err, sipstage.ErrNotFound, "another owner's session looks like a missing one")
	}
	assert.Nil(t, c.current())
}

// fakeCall counts the readers of its downlink audio.
type fakeCall struct {
	sipstage.Call
	frames  chan sipstage.AudioFrame
	readers atomic.Int32
}

func (f *fakeCall) ID() string { return "c_1" }

func (f *fakeCall) Audio() <-chan sipstage.AudioFrame {
	f.readers.Add(1)
	return f.frames
}

// On resume a call can be found twice; its audio is still sent once.
func TestAudioOfACallIsSentOnce(t *testing.T) {
	c := newConn(New(nil, nil, slog.New(slog.DiscardHandler)), engine.Principal{Name: "p"}, protocol.NewBinaryV1(), "test")
	call := &fakeCall{frames: make(chan sipstage.AudioFrame)}
	c.startAudio(call) // the session's media call
	c.startAudio(call) // the replayed call.answered
	require.Eventually(t, func() bool { return call.readers.Load() >= 1 }, time.Second, time.Millisecond)
	close(call.frames)
	c.wg.Wait()
	assert.Equal(t, int32(1), call.readers.Load())
}

// testClient is a gws client that may ignore the server's pings.
type testClient struct {
	gws.BuiltinEventHandler
	answerPings bool
	closed      chan struct{}
}

func (c *testClient) OnPing(socket *gws.Conn, payload []byte) {
	if c.answerPings {
		_ = socket.WritePong(payload)
	}
}

func (c *testClient) OnClose(*gws.Conn, error) { close(c.closed) }

func connect(t *testing.T, url string, answerPings bool) *testClient {
	t.Helper()
	c := &testClient{answerPings: answerPings, closed: make(chan struct{})}
	socket, resp, err := gws.NewClient(c, &gws.ClientOption{
		Addr:          "ws" + strings.TrimPrefix(url, "http") + "/v1/ws",
		RequestHeader: http.Header{"Sec-WebSocket-Protocol": {protocol.SubprotocolBinaryV1}},
	})
	require.NoError(t, err)
	_ = resp.Body.Close()
	go socket.ReadLoop()
	t.Cleanup(func() { _ = socket.NetConn().Close() })
	return c
}

// A client that stops answering pings is dropped; one that answers stays.
func TestSilentClientsAreDropped(t *testing.T) {
	h := New(fakePlatform{}, func(*http.Request) (engine.Principal, bool) { return engine.Principal{Name: "p"}, true }, slog.New(slog.DiscardHandler))
	h.timeouts = timeouts{ping: 50 * time.Millisecond, read: 200 * time.Millisecond, write: time.Second}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	silent, alive := connect(t, srv.URL, false), connect(t, srv.URL, true)
	select {
	case <-silent.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the silent client is still connected")
	}
	select {
	case <-alive.closed:
		t.Fatal("a client that answers pings was dropped")
	case <-time.After(400 * time.Millisecond):
	}
}

// doneSession is a session that never ends, for binding tests.
type doneSession struct{ fakeSession }

func (doneSession) ID() string            { return "s_1" }
func (doneSession) Done() <-chan struct{} { return make(chan struct{}) }

// A session resumed on a new connection while the old one still looks
// alive (a network failure not noticed yet) moves to the new connection.
func TestNewestConnectionTakesTheSession(t *testing.T) {
	h := New(nil, nil, slog.New(slog.DiscardHandler))
	old, fresh := newConn(h, engine.Principal{Name: "p"}, protocol.NewBinaryV1(), "old"), newConn(h, engine.Principal{Name: "p"}, protocol.NewBinaryV1(), "new")
	t.Cleanup(func() { old.cancel(); fresh.cancel() })
	s := doneSession{fakeSession{owner: "p"}}
	h.bind(s, old)
	h.bind(s, fresh)
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Same(t, fresh, h.bindings["s_1"].conn)
}
