package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/app"
	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/client"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const token = "test-token-0123456789"

// httpClient does not keep connections, so servers shut down promptly.
var httpClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

type platform struct {
	srv   *app.Server
	ws    string
	api   string
	admin string
}

func startServer(t *testing.T) *platform {
	t.Helper()
	cfg, err := config.Parse(fmt.Appendf(nil, `
region: test
admin: {listen: "127.0.0.1:0"}
api:
  listen: "127.0.0.1:0"
  tokens: [{token: %q, owner: probe, numbers: ["9*"], dial_targets: ["127.0.0.1"]}]
sip: {transports: [{transport: udp, listen: "127.0.0.1:0"}]}
media: {bind_ip: 127.0.0.1, port_min: 42000, port_max: 42999}
calls: {stats_interval: 200ms}
storage: {dir: %q}
`, token, t.TempDir()), func(string) (string, bool) { return "", false })
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	srv, err := app.StartServer(ctx, cfg, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		require.NoError(t, srv.Shutdown(5*time.Second))
	})
	return &platform{
		srv:   srv,
		ws:    "ws://" + srv.API.Addr().String() + "/v1/ws",
		api:   "http://" + srv.API.Addr().String(),
		admin: "http://" + srv.Admin.Addr().String(),
	}
}

// eventLog keeps every event so tests can look them up in any order.
type eventLog struct {
	mu     sync.Mutex
	events []sipstage.Event
}

func record(s sipstage.Session) *eventLog {
	l := &eventLog{}
	go func() {
		for e := range s.Events(context.Background(), 0) {
			l.mu.Lock()
			l.events = append(l.events, e)
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *eventLog) waitFor(t *testing.T, kind string) sipstage.Event {
	t.Helper()
	var found sipstage.Event
	require.Eventually(t, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, e := range l.events {
			if e.Kind() == kind {
				found = e
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "waiting for %s", kind)
	return found
}

func (l *eventLog) last() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 {
		return 0
	}
	return l.events[len(l.events)-1].Header().Seq
}

func get(t *testing.T, url string, out any) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		if w, ok := out.(*[]byte); ok {
			*w = body
		} else if resp.StatusCode == http.StatusOK {
			require.NoError(t, json.Unmarshal(body, out))
		}
	}
	return resp.StatusCode
}

func TestRemoteProbeFlow(t *testing.T) {
	p := startServer(t)
	c := client.New(p.ws, token)
	s, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioPCM16k})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := record(s)

	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{Number: "5550100"})
	require.ErrorIs(t, err, sipstage.ErrNumberForbidden, "the token allows only 9*")

	caller := siptest.NewCaller(t)
	type result struct {
		call *siptest.Call
		err  error
	}
	done := make(chan result, 1)
	go func() {
		call, err := caller.Invite(t.Context(), p.srv.SIP.Addr(sipstage.TransportUDP), r.Number)
		done <- result{call, err}
	}()

	incoming := events.waitFor(t, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	call, ok := s.Call(incoming.CallID)
	require.True(t, ok)
	assert.Equal(t, incoming.CallID, call.ID())
	assert.Equal(t, r.Number, call.Info().Number)
	require.NoError(t, call.Ring(t.Context()))
	require.NoError(t, call.EarlyMedia(t.Context()))
	assert.Equal(t, sipstage.StateEarly, call.State())
	events.waitFor(t, sipstage.KindCallEarlyMedia)
	require.NoError(t, call.Answer(t.Context()))
	assert.Equal(t, sipstage.StateAnswered, call.State())
	res := <-done
	require.NoError(t, res.err)
	assert.Equal(t, []int{180, 183, 200}, res.call.Responses())

	// Uplink: 16 kHz from the consumer, resampled by the platform.
	require.NoError(t, call.DetectSpeech(t.Context(), &audio.SpeechConfig{ThresholdDBFS: -45, MinSpeech: 60 * time.Millisecond, MinSilence: 300 * time.Millisecond}))
	require.NoError(t, call.StartRecording(t.Context(), sipstage.RecordRequest{}))
	tone := audio.Tone(440, audio.FrameDuration, audio.Rate16k, 8000)
	for range 10 {
		require.NoError(t, call.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM16k, Data: audio.EncodePCM16LE(nil, tone)}))
	}
	require.NoError(t, call.Mark(t.Context(), "spoken"))

	heard := make(chan float64, 1)
	go func() {
		_, level := res.call.Receive(300 * time.Millisecond)
		heard <- level
	}()
	res.call.SendTone(25, 8000)
	assert.Greater(t, <-heard, -40.0, "the caller hears what the consumer sent")

	events.waitFor(t, sipstage.KindMediaMark)
	speech := events.waitFor(t, sipstage.KindMediaSpeechStart)
	answered := events.waitFor(t, sipstage.KindCallAnswered)
	assert.Greater(t, speech.Header().At, answered.Header().At)

	// The caller's tone arrives intact: the platform writes pooled frames
	// without copying them, and the consumer releases each one.
	require.Eventually(t, func() bool { return len(call.Audio()) > 0 }, 2*time.Second, 5*time.Millisecond)
	loudest := audio.SilenceDBFS
	for range len(call.Audio()) {
		f := <-call.Audio()
		assert.Equal(t, sipstage.AudioPCM16k, f.Format)
		assert.Len(t, f.Data, 2*audio.SamplesPerFrame(audio.Rate16k))
		assert.Positive(t, f.At)
		loudest = max(loudest, audio.DBFS(audio.DecodePCM16LE(nil, f.Data)))
		f.Release()
	}
	assert.Greater(t, loudest, -40.0, "the caller's tone reached the consumer")

	require.NoError(t, call.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "4"}))
	dtmf := events.waitFor(t, sipstage.KindMediaDTMFTx).(*sipstage.MediaDTMF)
	assert.Equal(t, "4", dtmf.Digit)
	assert.Equal(t, 100*time.Millisecond, dtmf.Duration)

	require.NoError(t, call.ClearAudio(t.Context()))
	require.NoError(t, call.StopRecording(t.Context()))
	rec := events.waitFor(t, sipstage.KindRecordingReady).(*sipstage.RecordingReady)
	require.NoError(t, call.Hangup(t.Context()))
	ended := events.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
	<-call.Done()
	assert.ErrorIs(t, call.Hangup(t.Context()), sipstage.ErrCallEnded)

	// REST: history, events and the recording.
	var calls struct {
		Calls []struct {
			ID    string `json:"id"`
			Cause string `json:"cause"`
		} `json:"calls"`
	}
	require.Equal(t, http.StatusOK, get(t, p.api+"/v1/calls?number="+r.Number, &calls))
	require.Len(t, calls.Calls, 1)
	assert.Equal(t, sipstage.CauseLocalHangup, calls.Calls[0].Cause)

	var log struct {
		Events []map[string]any `json:"events"`
	}
	require.Equal(t, http.StatusOK, get(t, p.api+"/v1/calls/"+incoming.CallID+"/events", &log))
	assert.Equal(t, "call.incoming", log.Events[0]["type"])

	var wav []byte
	require.Equal(t, http.StatusOK, get(t, p.api+"/v1/recordings/"+rec.RecordingID, &wav))
	format, _, err := audio.ReadWAV(bytes.NewReader(wav))
	require.NoError(t, err)
	assert.Equal(t, 2, format.Channels)

	var numbers struct {
		Numbers []map[string]any `json:"numbers"`
	}
	require.Equal(t, http.StatusOK, get(t, p.api+"/v1/numbers", &numbers))
	assert.Len(t, numbers.Numbers, 1)
}

// With reconnection off, the caller resumes a detached session itself.
func TestResumeAfterDisconnect(t *testing.T) {
	p := startServer(t)
	c := client.New(p.ws, token, client.WithReconnect(false))
	s, err := c.Open(t.Context(), sipstage.SessionOptions{DetachTimeout: 5 * time.Second})
	require.NoError(t, err)
	events := record(s)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	events.waitFor(t, sipstage.KindNumberReserved)
	seen := events.last()

	// Drop the connection without closing the session.
	client.DropConnection(s)
	<-s.Done()

	// The number keeps routing while detached; the call shows up after resume.
	caller := siptest.NewCaller(t)
	go func() { _, _ = caller.Invite(context.Background(), p.srv.SIP.Addr(sipstage.TransportUDP), r.Number) }()
	require.Eventually(t, func() bool { return p.srv.Engine.Stats().CallsActive == 1 }, 5*time.Second, 10*time.Millisecond)

	resumed, err := c.Resume(t.Context(), s.ID(), seen)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resumed.Close() })
	again := record(resumed)
	incoming := again.waitFor(t, sipstage.KindCallIncoming)
	assert.Greater(t, incoming.Header().Seq, seen)
	_, ok := resumed.Call(incoming.Header().CallID)
	assert.True(t, ok)
}

// With reconnection on (the default), a dropped connection does not end
// the session: the client resumes it, and events and commands go on.
func TestReconnectsAfterADroppedConnection(t *testing.T) {
	p := startServer(t)
	s, err := client.New(p.ws, token).Open(t.Context(), sipstage.SessionOptions{DetachTimeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := record(s)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	events.waitFor(t, sipstage.KindNumberReserved)

	client.DropConnection(s)
	// While detached, a call comes in; its event reaches the same session.
	caller := siptest.NewCaller(t)
	go func() { _, _ = caller.Invite(context.Background(), p.srv.SIP.Addr(sipstage.TransportUDP), r.Number) }()
	incoming := events.waitFor(t, sipstage.KindCallIncoming)
	select {
	case <-s.Done():
		t.Fatal("the session ended with its connection")
	default:
	}
	require.Eventually(t, func() bool {
		_, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "commands work again once resumed")
	call, ok := s.Call(incoming.Header().CallID)
	require.True(t, ok)
	require.NoError(t, call.Reject(t.Context(), 486, "Busy Here"))
	events.waitFor(t, sipstage.KindCallEnded)
}

// A session the platform has ended cannot be resumed: the client stops
// trying at once instead of waiting out the detach timeout.
func TestReconnectGivesUpOnAnEndedSession(t *testing.T) {
	p := startServer(t)
	c := client.New(p.ws, token, client.WithLogger(slog.New(slog.DiscardHandler)))
	s, err := c.Open(t.Context(), sipstage.SessionOptions{DetachTimeout: time.Minute})
	require.NoError(t, err)

	platformSide, ok := p.srv.Engine.Session(s.ID())
	require.True(t, ok)
	require.NoError(t, platformSide.Close())
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client kept resuming a session that no longer exists")
	}
	_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{})
	assert.Error(t, err)
}

func TestResumeUnknownSession(t *testing.T) {
	p := startServer(t)
	_, err := client.New(p.ws, token).Resume(t.Context(), "s_missing", 0)
	assert.ErrorIs(t, err, sipstage.ErrNotFound)
}

func TestDetachedSessionCloses(t *testing.T) {
	p := startServer(t)
	s, err := client.New(p.ws, token).Open(t.Context(), sipstage.SessionOptions{})
	require.NoError(t, err)
	id := s.ID()
	client.DropConnection(s)
	require.Eventually(t, func() bool {
		_, ok := p.srv.Engine.Session(id)
		return !ok
	}, 5*time.Second, 10*time.Millisecond, "without DetachTimeout the session ends with its connection")
}

func TestUnauthorized(t *testing.T) {
	p := startServer(t)
	_, err := client.New(p.ws, "wrong-token-0123456789").Open(t.Context(), sipstage.SessionOptions{})
	require.ErrorIs(t, err, sipstage.ErrUnauthorized)

	resp, err := httpClient.Get(p.api + "/v1/calls")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestCommandErrorsCarryCodes(t *testing.T) {
	p := startServer(t)
	s, err := client.New(p.ws, token).Open(t.Context(), sipstage.SessionOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	assert.ErrorIs(t, s.Release(t.Context(), "90000000000"), sipstage.ErrNotFound)
	_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{TTL: -time.Second})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestAdminEndpoints(t *testing.T) {
	p := startServer(t)
	resp, err := httpClient.Get(p.admin + "/readyz")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	resp, err = httpClient.Get(p.admin + "/metrics")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Contains(t, string(body), `sipstage_sessions_active{region="test"} 0`)
	assert.Contains(t, string(body), `sipstage_calls_ended_total{region="test",cause="remote_hangup"} 0`)
}

func TestAssetUploadAndPlay(t *testing.T) {
	p := startServer(t)
	path := filepath.Join(t.TempDir(), "beep.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	w, err := audio.NewWAVWriter(f, audio.WAVFormat{Rate: audio.Rate8k, Channels: 1})
	require.NoError(t, err)
	require.NoError(t, w.Write(audio.Tone(1000, 100*time.Millisecond, audio.Rate8k, 8000)))
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.api+"/v1/assets?name=beep.wav", bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	var asset struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&asset))
	_ = resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	caller := siptest.NewCaller(t) // before the session, so it is cleaned up after it
	s, err := client.New(p.ws, token).Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := record(s)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	go func() { _, _ = caller.Invite(context.Background(), p.srv.SIP.Addr(sipstage.TransportUDP), r.Number) }()
	incoming := events.waitFor(t, sipstage.KindCallIncoming)
	call, _ := s.Call(incoming.Header().CallID)
	require.NoError(t, call.Answer(t.Context()))
	require.NoError(t, call.Play(t.Context(), sipstage.PlayRequest{AssetID: asset.ID}))
	done := events.waitFor(t, sipstage.KindMediaPlayDone).(*sipstage.MediaPlayDone)
	assert.Equal(t, asset.ID, done.AssetID)
	assert.ErrorIs(t, call.Play(t.Context(), sipstage.PlayRequest{AssetID: "a_missing"}), sipstage.ErrNotFound)
}

func TestRemoteDial(t *testing.T) {
	p := startServer(t)
	c := client.New(p.ws, token)
	callee, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = callee.Close() })
	calleeEvents := record(callee)
	r, err := callee.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)

	caller, err := c.Open(t.Context(), sipstage.SessionOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	callerEvents := record(caller)

	_, err = caller.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@203.0.113.9:5060"})
	require.ErrorIs(t, err, sipstage.ErrDialForbidden)

	out, err := caller.Dial(t.Context(), sipstage.DialRequest{Target: "sip:" + r.Number + "@" + p.srv.SIP.Addr(sipstage.TransportUDP).String()})
	require.NoError(t, err)
	assert.Equal(t, sipstage.DirectionOutbound, out.Info().Direction)

	incoming := calleeEvents.waitFor(t, sipstage.KindCallIncoming)
	in, _ := callee.Call(incoming.Header().CallID)
	require.NoError(t, in.Answer(t.Context()))
	callerEvents.waitFor(t, sipstage.KindCallAnswered)
	require.Eventually(t, func() bool { return out.State() == sipstage.StateAnswered }, 2*time.Second, 5*time.Millisecond)

	tone := audio.EncodePCM16LE(nil, audio.Tone(440, 200*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, out.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	f := <-out.Audio()
	assert.Equal(t, sipstage.AudioPCM8k, f.Format)

	require.NoError(t, out.Hangup(t.Context()))
	<-out.Done()
	ended := callerEvents.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
	assert.Equal(t, sipstage.CauseRemoteHangup, calleeEvents.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded).Cause)
}

// Different clients can connect to the same server with different codecs
// concurrently (binary sipstage.v1 and text sipstage.v1.json), and a detached
// session can be resumed across codecs.
func TestMixedProtocolsAndCrossProtocolResume(t *testing.T) {
	p := startServer(t)

	binClient := client.New(p.ws, token, client.WithProtocol(protocol.NewBinaryV1), client.WithReconnect(false))
	jsonClient := client.New(p.ws, token, client.WithProtocol(protocol.NewJSONV1), client.WithReconnect(false))

	callee, err := binClient.Open(t.Context(), sipstage.SessionOptions{
		Audio:         sipstage.AudioPCM8k,
		DetachTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	calleeEvents := record(callee)
	r, err := callee.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)

	caller, err := jsonClient.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioPCM8k})
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	callerEvents := record(caller)

	out, err := caller.Dial(t.Context(), sipstage.DialRequest{Target: "sip:" + r.Number + "@" + p.srv.SIP.Addr(sipstage.TransportUDP).String()})
	require.NoError(t, err)

	incoming := calleeEvents.waitFor(t, sipstage.KindCallIncoming)
	in, _ := callee.Call(incoming.Header().CallID)
	require.NoError(t, in.Answer(t.Context()))
	callerEvents.waitFor(t, sipstage.KindCallAnswered)

	// Two-way audio across binary callee and JSON+base64 caller.
	tone := audio.EncodePCM16LE(nil, audio.Tone(440, 200*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, out.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	f := <-in.Audio()
	assert.Equal(t, sipstage.AudioPCM8k, f.Format)
	f.Release()

	// Detach the binary callee session, then resume it using the JSON codec.
	sessionID := callee.ID()
	afterSeq := calleeEvents.last()
	client.DropConnection(callee)
	<-callee.Done()

	resumed, err := jsonClient.Resume(t.Context(), sessionID, afterSeq)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resumed.Close() })
	resumedEvents := record(resumed)

	require.NoError(t, out.Hangup(t.Context()))
	<-out.Done()
	ended := resumedEvents.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRemoteHangup, ended.Cause)
}

// General SIP call control primitives: hold/unhold, refer, arbitrary in-dialog
// request/respond, digest challenge, and ignore.
func TestSIPCallControlPrimitives(t *testing.T) {
	p := startServer(t)
	c := client.New(p.ws, token, client.WithProtocol(protocol.NewJSONV1))

	callee, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = callee.Close() })
	calleeEvents := record(callee)
	r, err := callee.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)

	caller, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	callerEvents := record(caller)
	target := "sip:" + r.Number + "@" + p.srv.SIP.Addr(sipstage.TransportUDP).String()

	// 1. Challenge (401): callee challenges, caller receives 401 rejection.
	t.Run("challenge", func(t *testing.T) {
		out, err := caller.Dial(t.Context(), sipstage.DialRequest{Target: target})
		require.NoError(t, err)
		inc := calleeEvents.waitFor(t, sipstage.KindCallIncoming)
		in, _ := callee.Call(inc.Header().CallID)
		require.NoError(t, in.Challenge(t.Context(), sipstage.ChallengeRequest{Realm: "example.com"}))
		<-out.Done()
		ended := callerEvents.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded)
		assert.Equal(t, 401, ended.Code)
	})

	// 2. Ignore: callee ignores, stays open past unattended timeout until caller hangs up (CANCEL).
	t.Run("ignore", func(t *testing.T) {
		s2, err := c.Open(t.Context(), sipstage.SessionOptions{
			Audio:      sipstage.AudioNone,
			Unattended: sipstage.UnattendedPolicy{After: 80 * time.Millisecond, Code: 486},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s2.Close() })
		ev2 := record(s2)
		r2, err := s2.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		out, err := caller.Dial(t.Context(), sipstage.DialRequest{
			Target: "sip:" + r2.Number + "@" + p.srv.SIP.Addr(sipstage.TransportUDP).String(),
		})
		require.NoError(t, err)
		inc := ev2.waitFor(t, sipstage.KindCallIncoming)
		in, _ := s2.Call(inc.Header().CallID)
		require.NoError(t, in.Ignore(t.Context()))

		time.Sleep(150 * time.Millisecond)
		assert.Equal(t, sipstage.StateIncoming, in.State(), "ignored call was not rejected by unattended policy")

		require.NoError(t, out.Hangup(t.Context()))
		<-out.Done()
		ended := ev2.waitFor(t, sipstage.KindCallEnded).(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseRemoteCancel, ended.Cause)
	})

	// 3. Established dialog primitives: Hold, Unhold, Refer, Request/Respond.
	t.Run("in-dialog", func(t *testing.T) {
		sCallee, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sCallee.Close() })
		evCallee := record(sCallee)
		r3, err := sCallee.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		out, err := caller.Dial(t.Context(), sipstage.DialRequest{
			Target: "sip:" + r3.Number + "@" + p.srv.SIP.Addr(sipstage.TransportUDP).String(),
		})
		require.NoError(t, err)
		inc := evCallee.waitFor(t, sipstage.KindCallIncoming)
		in, _ := sCallee.Call(inc.Header().CallID)
		require.NoError(t, in.Answer(t.Context()))
		evCallee.waitFor(t, sipstage.KindCallAnswered)
		require.Eventually(t, func() bool { return out.State() == sipstage.StateAnswered }, 2*time.Second, 5*time.Millisecond)

		// Hold & Unhold
		require.NoError(t, out.Hold(t.Context()))
		reoffer := evCallee.waitFor(t, sipstage.KindCallReoffer).(*sipstage.CallReoffer)
		assert.True(t, reoffer.Accepted)
		assert.Equal(t, "sendonly", reoffer.Direction)

		require.NoError(t, out.Unhold(t.Context()))
		require.Eventually(t, func() bool {
			evCallee.mu.Lock()
			defer evCallee.mu.Unlock()
			count := 0
			for _, e := range evCallee.events {
				if ro, ok := e.(*sipstage.CallReoffer); ok && ro.Accepted && ro.Direction == "sendrecv" {
					count++
				}
			}
			return count >= 1
		}, 2*time.Second, 5*time.Millisecond)

		// Refer
		require.NoError(t, out.Refer(t.Context(), sipstage.ReferRequest{ReferTo: "sip:agent@example.com"}))
		refEv := evCallee.waitFor(t, sipstage.KindCallRefer).(*sipstage.CallRefer)
		assert.Equal(t, "sip:agent@example.com", refEv.ReferTo)

		// Arbitrary in-dialog Request & Respond (MESSAGE)
		doneReq := make(chan sipstage.SIPResponse, 1)
		errReq := make(chan error, 1)
		go func() {
			resp, err := out.Request(t.Context(), sipstage.SIPRequest{
				Method:      "MESSAGE",
				ContentType: "text/plain",
				Headers:     []sipstage.Header{{Name: "X-Custom", Value: "ping"}},
				Body:        "hello",
			})
			if err != nil {
				errReq <- err
				return
			}
			doneReq <- resp
		}()

		reqEv := evCallee.waitFor(t, sipstage.KindCallRequest).(*sipstage.CallRequest)
		assert.Equal(t, "MESSAGE", reqEv.Method)
		assert.Equal(t, "hello", reqEv.Body)
		require.NoError(t, in.Respond(t.Context(), sipstage.SIPRespondRequest{
			RequestID:   reqEv.RequestID,
			Code:        200,
			Reason:      "OK",
			ContentType: "text/plain",
			Headers:     []sipstage.Header{{Name: "X-Reply", Value: "pong"}},
			Body:        "world",
		}))

		select {
		case err := <-errReq:
			t.Fatalf("request failed: %v", err)
		case resp := <-doneReq:
			assert.Equal(t, 200, resp.Code)
			assert.Equal(t, "world", resp.Body)
			assert.Equal(t, []string{"pong"}, resp.Headers["X-Reply"])
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SIP response")
		}

		require.NoError(t, out.Hangup(t.Context()))
		<-out.Done()
	})
}

func TestSessionRegisterAndUnregisterOverWebSocket(t *testing.T) {
	regSrv := siptest.NewRegistrar(t)
	p := startServer(t)

	s, err := client.New(p.ws, token, client.WithProtocol(protocol.NewJSONV1)).Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := record(s)

	reg, err := s.Register(t.Context(), sipstage.RegisterRequest{
		AOR:     "sip:3001@pbx.example.com",
		Proxy:   "sip:" + regSrv.Addr,
		Expires: 30 * time.Second,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, reg.ID)
	assert.Equal(t, "sip:3001@pbx.example.com", reg.AOR)
	events.waitFor(t, sipstage.KindRegistrationActive)

	require.NoError(t, s.Unregister(t.Context(), reg.ID))
	ended := events.waitFor(t, sipstage.KindRegistrationEnded).(*sipstage.RegistrationEnded)
	assert.Equal(t, reg.ID, ended.ID)
	assert.Equal(t, sipstage.ReleaseRequested, ended.Reason)
	select {
	case <-regSrv.Unregistered():
	case <-time.After(3 * time.Second):
		t.Fatal("unregister did not send Expires: 0")
	}
}
