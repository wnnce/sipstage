package local_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

func startPlatform(t *testing.T) *local.Platform {
	t.Helper()
	return startPlatformWith(t, `{transports: [{transport: udp, listen: "127.0.0.1:0"}]}`)
}

// startPlatformWith starts a platform whose sip section is sipYAML.
func startPlatformWith(t *testing.T, sipYAML string) *local.Platform {
	t.Helper()
	cfg, err := local.ParseConfig(fmt.Appendf(nil, `
region: test
admin: {listen: "127.0.0.1:0"}
api: {listen: "127.0.0.1:0"}
sip: %s
media: {bind_ip: 127.0.0.1, port_min: 41000, port_max: 41999}
calls: {stats_interval: 200ms, rtcp_interval: 100ms, media_timeout: 2s}
storage: {dir: %q}
`, sipYAML, t.TempDir()), func(string) (string, bool) { return "", false })
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	p, err := local.Start(ctx, cfg, slog.New(slog.DiscardHandler), local.Options{Owner: "probe"})
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		p.Close()
	})
	return p
}

// eventLog keeps every event of a session so tests can look them up in any order.
type eventLog struct {
	mu     sync.Mutex
	events []sipstage.Event
}

func eventStream(t *testing.T, s sipstage.Session) *eventLog {
	t.Helper()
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

// all returns a snapshot of the events so far.
func (l *eventLog) all() []sipstage.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *eventLog) find(kind string) sipstage.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if e.Kind() == kind {
			return e
		}
	}
	return nil
}

// waitFor returns the first event of kind, waiting for it to arrive.
func waitFor(t *testing.T, events *eventLog, kind string) sipstage.Event {
	t.Helper()
	var found sipstage.Event
	require.Eventually(t, func() bool {
		found = events.find(kind)
		return found != nil
	}, 5*time.Second, 5*time.Millisecond, "waiting for %s", kind)
	return found
}

func openSession(t *testing.T, p *local.Platform, opts sipstage.SessionOptions) (sipstage.Session, *eventLog, string) {
	t.Helper()
	s, err := p.Open(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := eventStream(t, s)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	return s, events, r.Number
}

type inviteResult struct {
	call *siptest.Call
	err  error
}

func invite(ctx context.Context, caller *siptest.Caller, p *local.Platform, number string) <-chan inviteResult {
	out := make(chan inviteResult, 1)
	go func() {
		c, err := caller.Invite(ctx, p.SIPAddr(sipstage.TransportUDP), number)
		out <- inviteResult{c, err}
	}()
	return out
}

func TestOutboundProbeFlow(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioPCM8k, SIPTrace: true})

	caller := siptest.NewCaller(t)
	result := invite(t.Context(), caller, p, number)

	incoming := waitFor(t, events, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	assert.Equal(t, number, incoming.Number)
	assert.Equal(t, "udp", incoming.Transport)
	assert.Equal(t, []string{"PCMA", "PCMU", "G729", "G722", "TELEPHONE-EVENT"}, incoming.Codecs)
	invSIP := waitFor(t, events, sipstage.KindSIPRx).(*sipstage.SIPMessage)
	assert.True(t, strings.HasPrefix(invSIP.Message, "INVITE sip:"+number), "the INVITE is the first traced message")
	assert.Equal(t, incoming.CallID, invSIP.CallID)

	call, ok := s.Call(incoming.CallID)
	require.True(t, ok)
	require.NoError(t, call.Ring(t.Context()))
	require.NoError(t, call.Answer(t.Context(), sipstage.Header{Name: "X-Probe", Value: "1"}))
	answered := waitFor(t, events, sipstage.KindCallAnswered).(*sipstage.CallAnswered)
	assert.Equal(t, "PCMA", answered.Codec)

	res := <-result
	require.NoError(t, res.err)
	assert.Contains(t, res.call.Responses(), 180)
	assert.Equal(t, 200, res.call.Responses()[len(res.call.Responses())-1])

	require.NoError(t, call.DetectSpeech(t.Context(), &audio.SpeechConfig{ThresholdDBFS: -45, MinSpeech: 60 * time.Millisecond, MinSilence: 400 * time.Millisecond}))
	require.NoError(t, call.StartRecording(t.Context(), sipstage.RecordRequest{}))
	greeting := audio.Tone(440, 200*time.Millisecond, audio.Rate8k, 8000)
	require.NoError(t, call.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: audio.EncodePCM16LE(nil, greeting)}))
	require.NoError(t, call.Mark(t.Context(), "greeting"))

	// The caller hears the greeting while it talks back.
	heard := make(chan float64, 1)
	go func() {
		_, level := res.call.Receive(300 * time.Millisecond)
		heard <- level
	}()
	res.call.SendTone(25, 8000)
	assert.Greater(t, <-heard, -40.0, "caller received the greeting")

	mark := waitFor(t, events, sipstage.KindMediaMark).(*sipstage.MediaMark)
	assert.Equal(t, "greeting", mark.Name)
	speech := waitFor(t, events, sipstage.KindMediaSpeechStart)
	assert.Greater(t, speech.Header().At, answered.At, "speech starts after the answer, on the platform clock")

	frames := 0
	for range len(call.Audio()) {
		f := <-call.Audio()
		assert.Equal(t, sipstage.AudioPCM8k, f.Format)
		frames++
	}
	assert.GreaterOrEqual(t, frames, 20)

	require.NoError(t, call.StopRecording(t.Context()))
	rec := waitFor(t, events, sipstage.KindRecordingReady).(*sipstage.RecordingReady)
	assert.Greater(t, rec.Duration, 400*time.Millisecond)

	require.NoError(t, call.Hangup(t.Context()))
	select {
	case <-res.call.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not receive BYE")
	}
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
	assert.GreaterOrEqual(t, ended.Stats.RxPackets, uint64(25))
	assert.Positive(t, ended.Stats.TxPackets)

	// The BYE went out from the SIP listening socket and was traced.
	bye := traced(events, "tx", "BYE ")
	require.NotNil(t, bye, "BYE is in the SIP trace")
	assert.Contains(t, bye.Message, "Via: SIP/2.0/UDP "+p.SIPAddr(sipstage.TransportUDP).String())
}

func TestUnknownNumberIs404(t *testing.T) {
	p := startPlatform(t)
	caller := siptest.NewCaller(t)
	_, err := caller.Invite(t.Context(), p.SIPAddr(sipstage.TransportUDP), "90000000000")
	require.ErrorIs(t, err, siptest.ErrRejected)
	assert.ErrorContains(t, err, "404")
}

func TestRejectWithCode(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{})
	result := invite(t.Context(), siptest.NewCaller(t), p, number)

	incoming := waitFor(t, events, sipstage.KindCallIncoming)
	call, _ := s.Call(incoming.Header().CallID)
	require.NoError(t, call.Reject(t.Context(), 486, "Busy Here"))

	res := <-result
	require.ErrorIs(t, res.err, siptest.ErrRejected)
	assert.ErrorContains(t, res.err, "486")
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRejected, ended.Cause)
	assert.Equal(t, 486, ended.Code)
	assert.Equal(t, "Busy Here", ended.Reason)
}

func TestRemoteHangup(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})
	result := invite(t.Context(), siptest.NewCaller(t), p, number)

	incoming := waitFor(t, events, sipstage.KindCallIncoming)
	call, _ := s.Call(incoming.Header().CallID)
	require.NoError(t, call.Answer(t.Context()))
	res := <-result
	require.NoError(t, res.err)

	require.NoError(t, res.call.Bye(t.Context()))
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRemoteHangup, ended.Cause)
	assert.ErrorIs(t, call.Hangup(t.Context()), sipstage.ErrCallEnded)
}

func TestRemoteCancelBeforeAnswer(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{})
	ctx, cancel := context.WithCancel(t.Context())
	result := invite(ctx, siptest.NewCaller(t), p, number)

	incoming := waitFor(t, events, sipstage.KindCallIncoming)
	call, _ := s.Call(incoming.Header().CallID)
	require.NoError(t, call.Ring(t.Context()))
	time.Sleep(100 * time.Millisecond)
	cancel() // sipgo sends CANCEL

	res := <-result
	require.Error(t, res.err)
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRemoteCancel, ended.Cause)
}

func TestUnattendedPolicy(t *testing.T) {
	p := startPlatform(t)
	_, events, number := openSession(t, p, sipstage.SessionOptions{
		Unattended: sipstage.UnattendedPolicy{After: 200 * time.Millisecond, Code: 480},
	})
	_, err := siptest.NewCaller(t).Invite(t.Context(), p.SIPAddr(sipstage.TransportUDP), number)
	require.ErrorIs(t, err, siptest.ErrRejected)
	assert.ErrorContains(t, err, "480")
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseUnattended, ended.Cause)
}

func TestSessionCloseHangsUp(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{})
	result := invite(t.Context(), siptest.NewCaller(t), p, number)
	incoming := waitFor(t, events, sipstage.KindCallIncoming)
	call, _ := s.Call(incoming.Header().CallID)
	require.NoError(t, call.Answer(t.Context()))
	res := <-result
	require.NoError(t, res.err)

	require.NoError(t, s.Close())
	select {
	case <-res.call.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not receive BYE")
	}
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseSessionClosed, ended.Cause)
	released := waitFor(t, events, sipstage.KindNumberReleased).(*sipstage.NumberReleased)
	assert.Equal(t, sipstage.ReleaseClosed, released.Reason)
	_, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	assert.True(t, errors.Is(err, sipstage.ErrSessionClosed))
}

// The platform calls one of its own numbers: session B is the caller (UAC),
// session A the callee (UAS), over real SIP and RTP on loopback.
func TestPlatformCallsItself(t *testing.T) {
	p := startPlatform(t)
	a, aEvents, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})
	b, err := p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioPCM8k})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents := eventStream(t, b)

	out, err := b.Dial(t.Context(), sipstage.DialRequest{
		Target: "sip:" + number + "@" + p.SIPAddr(sipstage.TransportUDP).String(), From: "probe", DisplayName: "Probe",
	})
	require.NoError(t, err)
	assert.Equal(t, sipstage.DirectionOutbound, out.Info().Direction)

	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	assert.Contains(t, incoming.From, "sip:probe@")
	in, _ := a.Call(incoming.CallID)
	require.NoError(t, in.Ring(t.Context()))
	progress := waitFor(t, bEvents, sipstage.KindCallProgress).(*sipstage.CallProgress)
	assert.Contains(t, []int{100, 180}, progress.Code)
	require.NoError(t, in.Answer(t.Context()))

	answered := waitFor(t, bEvents, sipstage.KindCallAnswered).(*sipstage.CallAnswered)
	assert.Equal(t, "PCMA", answered.Codec)
	require.Eventually(t, func() bool { return out.State() == sipstage.StateAnswered }, 2*time.Second, 5*time.Millisecond)

	// Each side speaks; the other side detects it.
	cfg := audio.DefaultSpeechConfig()
	require.NoError(t, out.DetectSpeech(t.Context(), &cfg))
	require.NoError(t, in.DetectSpeech(t.Context(), &cfg))
	tone := audio.EncodePCM16LE(nil, audio.Tone(440, 300*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, out.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	require.NoError(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	waitFor(t, aEvents, sipstage.KindMediaSpeechStart)
	waitFor(t, bEvents, sipstage.KindMediaSpeechStart)
	f := <-out.Audio()
	assert.Equal(t, sipstage.AudioPCM8k, f.Format)

	require.NoError(t, out.Hangup(t.Context()))
	bEnded := waitFor(t, bEvents, sipstage.KindCallEnded).(*sipstage.CallEnded)
	aEnded := waitFor(t, aEvents, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseLocalHangup, bEnded.Cause)
	assert.Equal(t, sipstage.CauseRemoteHangup, aEnded.Cause)
	assert.Positive(t, bEnded.Stats.RxPackets)
}

func TestDialUnknownNumberIsRejected(t *testing.T) {
	p := startPlatform(t)
	s, err := p.Open(t.Context(), sipstage.SessionOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := eventStream(t, s)

	call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:90000000000@" + p.SIPAddr(sipstage.TransportUDP).String()})
	require.NoError(t, err)
	<-call.Done()
	ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRejected, ended.Cause)
	assert.Equal(t, 404, ended.Code)
	assert.Equal(t, "Not Found", ended.Reason, "the reason phrase received")
}

// Both sessions prefer G.722, so the call is wideband end to end.
func TestPlatformCallsItselfWithG722(t *testing.T) {
	p := startPlatform(t)
	opts := sipstage.SessionOptions{Audio: sipstage.AudioPCM16k, Codecs: []string{"g722", "pcma"}}
	a, aEvents, number := openSession(t, p, opts)
	b, err := p.Open(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents := eventStream(t, b)

	out, err := b.Dial(t.Context(), sipstage.DialRequest{Target: "sip:" + number + "@" + p.SIPAddr(sipstage.TransportUDP).String()})
	require.NoError(t, err)
	assert.Equal(t, []string{"G722", "PCMA", "TELEPHONE-EVENT"}, out.Info().Codecs, "offered in the session's order")
	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, _ := a.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))
	answered := waitFor(t, bEvents, sipstage.KindCallAnswered).(*sipstage.CallAnswered)
	assert.Equal(t, sipstage.CodecG722, answered.Codec)

	tone := audio.EncodePCM16LE(nil, audio.Tone(5000, 300*time.Millisecond, audio.Rate16k, 8000))
	require.NoError(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM16k, Data: tone}))
	loud := 0
	for f := range out.Audio() {
		assert.Len(t, f.Data, 640, "20 ms at 16 kHz")
		if audio.DBFS(audio.DecodePCM16LE(nil, f.Data)) > -20 {
			loud++
		}
		f.Release()
		if loud == 5 {
			break
		}
	}
	require.NoError(t, out.Hangup(t.Context()))
}

func TestSessionCodecsAreChecked(t *testing.T) {
	p := startPlatform(t)
	_, err := p.Open(t.Context(), sipstage.SessionOptions{Codecs: []string{"opus"}})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioG711, Codecs: []string{"G722"}})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument, "G.722 cannot be passed through as G.711")
}

// Dialing with an outbound proxy sends the INVITE to the proxy with a
// loose-routing Route header while keeping the Request-URI and From domain.
func TestDialThroughOutboundProxy(t *testing.T) {
	p := startPlatform(t)
	callee, calleeEvents, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})
	caller, err := p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	callerEvents := eventStream(t, caller)

	proxyAddr := p.SIPAddr(sipstage.TransportUDP).String()
	out, err := caller.Dial(t.Context(), sipstage.DialRequest{
		Target: "sip:" + number + "@pbx.example.com",
		Proxy:  "sip:" + proxyAddr,
		From:   "alice@tenant.example.com",
	})
	require.NoError(t, err)

	incoming := waitFor(t, calleeEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	assert.Equal(t, "sip:"+number+"@pbx.example.com", incoming.RequestURI)
	assert.Equal(t, "sip:alice@tenant.example.com", incoming.From)
	require.NotEmpty(t, incoming.Headers["Route"])
	assert.Contains(t, incoming.Headers["Route"][0], proxyAddr)
	assert.Contains(t, incoming.Headers["Route"][0], ";lr")

	in, _ := callee.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))
	waitFor(t, callerEvents, sipstage.KindCallAnswered)

	require.NoError(t, out.Hangup(t.Context()))
	waitFor(t, calleeEvents, sipstage.KindCallEnded)
	waitFor(t, callerEvents, sipstage.KindCallEnded)
}

// lastStats returns the latest media.stats of a session.
func lastStats(l *eventLog) sipstage.RTPStats {
	var st sipstage.RTPStats
	for _, e := range l.all() {
		if m, ok := e.(*sipstage.MediaStats); ok {
			st = m.RTPStats
		}
	}
	return st
}
