package local_test

import (
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

// ringing has session b call session a and returns both ends, unanswered.
func ringing(t *testing.T, p *local.Platform) (in, out sipstage.Call, aEvents, bEvents *eventLog) {
	t.Helper()
	opts := sipstage.SessionOptions{Audio: sipstage.AudioPCM8k}
	a, aEvents, number := openSession(t, p, opts)
	b, err := p.Open(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents = eventStream(t, b)
	out, err = b.Dial(t.Context(), sipstage.DialRequest{Target: "sip:" + number + "@" + p.SIPAddr(sipstage.TransportUDP).String()})
	require.NoError(t, err)
	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, _ = a.Call(incoming.CallID)
	return in, out, aEvents, bEvents
}

// An announcement before the answer: the caller hears it, records it and
// can send DTMF; the answer keeps the same media.
func TestEarlyMediaThenAnswer(t *testing.T) {
	p := startPlatform(t)
	in, out, aEvents, bEvents := ringing(t, p)
	assert.ErrorIs(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k}), sipstage.ErrInvalidState, "no media before early media")

	require.NoError(t, in.EarlyMedia(t.Context()))
	assert.ErrorIs(t, in.EarlyMedia(t.Context()), sipstage.ErrInvalidState, "only once")
	progress := waitFor(t, bEvents, sipstage.KindCallProgress).(*sipstage.CallProgress)
	assert.Equal(t, 183, progress.Code)
	early := waitFor(t, bEvents, sipstage.KindCallEarlyMedia).(*sipstage.CallEarlyMedia)
	assert.Equal(t, sipstage.CodecPCMA, early.Codec)
	waitFor(t, aEvents, sipstage.KindCallEarlyMedia)
	require.Eventually(t, func() bool { return out.State() == sipstage.StateEarly }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, sipstage.StateEarly, in.State())

	cfg := audio.DefaultSpeechConfig()
	require.NoError(t, out.DetectSpeech(t.Context(), &cfg))
	require.NoError(t, out.StartRecording(t.Context(), sipstage.RecordRequest{}))
	announcement := audio.EncodePCM16LE(nil, audio.Tone(440, 300*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: announcement}))
	speech := waitFor(t, bEvents, sipstage.KindMediaSpeechStart)
	require.NoError(t, out.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "1"}))
	assert.Equal(t, "1", waitFor(t, aEvents, sipstage.KindMediaDTMFRx).(*sipstage.MediaDTMF).Digit)

	require.NoError(t, in.Answer(t.Context()))
	answered := waitFor(t, bEvents, sipstage.KindCallAnswered).(*sipstage.CallAnswered)
	assert.Equal(t, early.MediaInfo, answered.MediaInfo, "the answer keeps the early media")
	assert.Less(t, speech.Header().At, answered.At, "heard before the answer")
	require.Eventually(t, func() bool { return out.State() == sipstage.StateAnswered }, 2*time.Second, 5*time.Millisecond)

	require.NoError(t, out.Hangup(t.Context()))
	ended := waitFor(t, bEvents, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
	assert.Less(t, ended.Duration, ended.At-early.At, "the duration counts from the answer")
	waitFor(t, bEvents, sipstage.KindRecordingReady)
}

// A carrier plays an announcement, then refuses the call.
func TestEarlyMediaThenReject(t *testing.T) {
	p := startPlatform(t)
	in, out, _, bEvents := ringing(t, p)
	require.NoError(t, in.EarlyMedia(t.Context()))
	waitFor(t, bEvents, sipstage.KindCallEarlyMedia)
	announcement := audio.EncodePCM16LE(nil, audio.Tone(440, 200*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: announcement}))
	f := <-out.Audio()
	f.Release()

	require.NoError(t, in.Reject(t.Context(), 404, "Not Found"))
	ended := waitFor(t, bEvents, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Equal(t, sipstage.CauseRejected, ended.Cause)
	assert.Equal(t, 404, ended.Code)
	assert.Zero(t, ended.Duration)
	assert.Positive(t, ended.Stats.RxPackets, "the announcement arrived")
	assert.Nil(t, bEvents.find(sipstage.KindCallAnswered))
}

// Reliable provisional responses are not supported, so a caller that
// requires them is refused.
func TestRequire100relIsRefused(t *testing.T) {
	p := startPlatform(t)
	_, _, number := openSession(t, p, sipstage.SessionOptions{})
	caller := siptest.NewCaller(t)
	caller.Headers = []sip.Header{sip.NewHeader("Require", "timer, 100rel")}
	call, err := caller.Invite(t.Context(), p.SIPAddr(sipstage.TransportUDP), number)
	require.ErrorIs(t, err, siptest.ErrRejected)
	assert.Contains(t, call.Responses(), 420)
}
