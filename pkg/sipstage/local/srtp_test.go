package local_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// The platform calls itself over TLS with SRTP required: both legs
// negotiate SDES-SRTP and the audio survives encryption both ways.
func TestPlatformCallsItselfWithSRTP(t *testing.T) {
	certs := siptest.NewTLS(t)
	p := startPlatformWith(t, fmt.Sprintf(`
  transports:
    - {transport: tls, listen: "127.0.0.1:0", srtp: required, cert_file: %q, key_file: %q, ca_file: %q}`,
		certs.CertFile, certs.KeyFile, certs.CertFile))
	a, aEvents, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})
	b, err := p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioPCM8k, SIPTrace: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents := eventStream(t, b)

	out, err := b.Dial(t.Context(), sipstage.DialRequest{
		Target: fmt.Sprintf("sip:%s@%s;transport=tls", number, p.SIPAddr(sipstage.TransportTLS)),
	})
	require.NoError(t, err)
	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, _ := a.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))

	assert.True(t, waitFor(t, aEvents, sipstage.KindCallAnswered).(*sipstage.CallAnswered).SRTP)
	assert.True(t, waitFor(t, bEvents, sipstage.KindCallAnswered).(*sipstage.CallAnswered).SRTP)
	invite := traced(bEvents, "tx", "INVITE ")
	require.NotNil(t, invite)
	assert.Contains(t, invite.Message, "RTP/SAVP")
	assert.Contains(t, invite.Message, "a=crypto:")

	cfg := audio.DefaultSpeechConfig()
	require.NoError(t, in.DetectSpeech(t.Context(), &cfg))
	require.NoError(t, out.DetectSpeech(t.Context(), &cfg))
	tone := audio.EncodePCM16LE(nil, audio.Tone(440, 300*time.Millisecond, audio.Rate8k, 8000))
	require.NoError(t, out.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	require.NoError(t, in.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: tone}))
	waitFor(t, aEvents, sipstage.KindMediaSpeechStart)
	waitFor(t, bEvents, sipstage.KindMediaSpeechStart)
	require.Eventually(t, func() bool {
		return lastStats(bEvents).RTCPReports > 0
	}, 3*time.Second, 20*time.Millisecond, "encrypted RTCP (SRTCP) gets through")

	require.NoError(t, out.Hangup(t.Context()))
	ended := waitFor(t, bEvents, sipstage.KindCallEnded).(*sipstage.CallEnded)
	assert.Positive(t, ended.Stats.RxPackets)
	assert.Zero(t, ended.Stats.RxLost)
	assert.Positive(t, ended.Stats.RTCPReports)
	assert.Zero(t, ended.Stats.TxLost)
}

// An offer that does not fit the transport's SRTP mode gets 488.
func TestSRTPMismatchIsRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		mode  string
		offer func(int) []byte
	}{
		"plain offer, srtp required": {"required", siptest.Offer},
		"srtp offer, srtp off":       {"off", siptest.OfferSRTP},
	} {
		t.Run(name, func(t *testing.T) {
			p := startPlatformWith(t, `{transports: [{transport: udp, listen: "127.0.0.1:0", srtp: `+tc.mode+`}]}`)
			s, events, number := openSession(t, p, sipstage.SessionOptions{})
			caller := siptest.NewCaller(t)
			caller.MakeOffer = tc.offer
			result := invite(t.Context(), caller, p, number)

			incoming := waitFor(t, events, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
			call, _ := s.Call(incoming.CallID)
			assert.ErrorIs(t, call.Answer(t.Context()), sipstage.ErrInvalidArgument)
			res := <-result
			require.ErrorIs(t, res.err, siptest.ErrRejected)
			assert.True(t, strings.HasSuffix(res.err.Error(), "488"), res.err)
		})
	}
}
