package engine

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func (f *fakeMediaFactory) last() *fakeMedia {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.medias[len(f.medias)-1]
}

func TestInboundSRTPModeFollowsTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media := testEngine(t, func(c *Config) {
			c.SRTP = map[string]sipstage.SRTPMode{sipstage.TransportUDP: sipstage.SRTPRequired}
		})
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		_, returned := dial(e, r.Number) // the fake dialog arrives over udp
		synctest.Wait()
		c := onlyCall(t, s)
		require.NoError(t, c.Answer(t.Context()))
		assert.Equal(t, sipstage.SRTPRequired, media.last().opts.SRTP)
		require.NoError(t, c.Hangup(t.Context()))
		<-returned
		require.NoError(t, s.Close())

		var answered *sipstage.CallAnswered
		for _, ev := range <-events {
			if a, ok := ev.(*sipstage.CallAnswered); ok {
				answered = a
			}
		}
		require.NotNil(t, answered)
		assert.True(t, answered.SRTP, "call.answered reports encrypted media")
	})
}

func TestDialSRTPMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media, _ := testEngineWithDialer(t, func(c *Config) {
			c.SRTP = map[string]sipstage.SRTPMode{sipstage.TransportTLS: sipstage.SRTPRequired}
		})
		s, _ := openDialSession(t, e)
		for _, tc := range []struct {
			req  sipstage.DialRequest
			want sipstage.SRTPMode
		}{
			{sipstage.DialRequest{Target: "sip:x@10.0.0.1;transport=tls"}, sipstage.SRTPRequired},
			{sipstage.DialRequest{Target: "sips:x@10.0.0.1"}, sipstage.SRTPRequired},
			{sipstage.DialRequest{Target: "sip:x@10.0.0.1"}, sipstage.SRTPOff},
			{sipstage.DialRequest{Target: "sip:x@10.0.0.1;transport=tls", SRTP: sipstage.SRTPOptional}, sipstage.SRTPOptional},
		} {
			call, err := s.Dial(t.Context(), tc.req)
			require.NoError(t, err, tc.req.Target)
			assert.Equal(t, tc.want, media.last().opts.SRTP, tc.req)
			require.NoError(t, call.Hangup(t.Context()))
			<-call.Done()
		}
		_, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@10.0.0.1", SRTP: "maybe"})
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	})
}
