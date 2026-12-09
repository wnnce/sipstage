package engine

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func openDialSession(t *testing.T, e *Engine) (*Session, <-chan []sipstage.Event) {
	t.Helper()
	s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
	require.NoError(t, err)
	return s, collect(s)
}

// A session that closes while an INVITE is being sent waits for that call:
// its call.ended reaches the log before the log closes.
func TestSessionClosingDuringDialWaitsForTheCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		s, events := openDialSession(t, e)
		closed := make(chan struct{})
		dialer.onDial = func() {
			go func() {
				_ = s.Close()
				close(closed)
			}()
			synctest.Wait() // the session is cancelled and its teardown waits
		}

		_, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:echo-test@198.51.100.187:5060"})
		require.NoError(t, err)
		<-closed
		got := <-events
		assert.Equal(t, []string{sipstage.KindCallDialing, sipstage.KindCallEnded}, kinds(got))
		assert.Equal(t, sipstage.CauseSessionClosed, got[1].(*sipstage.CallEnded).Cause)
	})
}

func TestDialAnswerAndHangup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media, dialer := testEngineWithDialer(t, nil)
		s, events := openDialSession(t, e)

		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:echo-test@198.51.100.187:5060", From: "probe"})
		require.NoError(t, err)
		assert.Equal(t, sipstage.StateDialing, call.State())
		assert.Equal(t, sipstage.DirectionOutbound, call.Info().Direction)
		d := dialer.last()

		d.steps <- 100
		d.steps <- 180
		synctest.Wait()
		assert.Equal(t, sipstage.StateRinging, call.State())
		assert.ErrorIs(t, call.Ring(t.Context()), sipstage.ErrInvalidState, "ringing is for inbound calls")

		time.Sleep(2 * time.Second)
		d.steps <- 200
		synctest.Wait()
		assert.Equal(t, sipstage.StateAnswered, call.State())
		require.NoError(t, call.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k}))

		time.Sleep(5 * time.Second)
		require.NoError(t, call.Hangup(t.Context()))
		<-call.Done()
		_, acked, byes, closed := d.snapshot()
		assert.True(t, acked)
		assert.Equal(t, 1, byes)
		assert.True(t, closed)
		assert.True(t, media.medias[0].closed)

		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, []string{
			sipstage.KindCallDialing, sipstage.KindCallProgress, sipstage.KindCallProgress,
			sipstage.KindCallAnswered, sipstage.KindCallEnded,
		}, kinds(got))
		assert.Equal(t, 180, got[2].(*sipstage.CallProgress).Code)
		assert.Equal(t, 2*time.Second, got[3].Header().At)
		ended := got[4].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
		assert.Equal(t, 5*time.Second, ended.Duration)
	})
}

func TestDialRejectedByRemote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		s, events := openDialSession(t, e)
		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:busy@10.0.0.1"})
		require.NoError(t, err)
		dialer.last().steps <- 486
		<-call.Done()

		require.NoError(t, s.Close())
		ended := (<-events)[1].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseRejected, ended.Cause)
		assert.Equal(t, 486, ended.Code)
		_, ok := s.MediaCall()
		assert.False(t, ok, "the media slot is released")
	})
}

func TestDialNoAnswerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		s, events := openDialSession(t, e)
		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@10.0.0.1", Timeout: 30 * time.Second})
		require.NoError(t, err)
		<-call.Done()
		synctest.Wait()
		cancelled, acked, byes, _ := dialer.last().snapshot()
		assert.True(t, cancelled, "the INVITE is cancelled")
		assert.False(t, acked)
		assert.Zero(t, byes)

		require.NoError(t, s.Close())
		ended := (<-events)[1].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseNoAnswer, ended.Cause)
		assert.Equal(t, 30*time.Second, ended.At)
	})
}

func TestHangupWhileDialing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		s, events := openDialSession(t, e)
		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@10.0.0.1"})
		require.NoError(t, err)
		dialer.last().steps <- 180
		require.NoError(t, call.Hangup(t.Context()))
		<-call.Done()
		synctest.Wait()
		cancelled, _, _, _ := dialer.last().snapshot()
		assert.True(t, cancelled)

		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, sipstage.CauseLocalHangup, got[len(got)-1].(*sipstage.CallEnded).Cause)
	})
}

func TestRemoteByeEndsOutboundCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		s, _ := openDialSession(t, e)
		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@10.0.0.1"})
		require.NoError(t, err)
		d := dialer.last()
		d.steps <- 200
		synctest.Wait()
		d.end() // remote BYE
		<-call.Done()
		_, _, byes, _ := d.snapshot()
		assert.Zero(t, byes, "no BYE back to a remote hangup")
		require.NoError(t, s.Close())
	})
}

func TestDialChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		limited, err := e.Open(t.Context(), Principal{Name: "p", DialTargets: []string{"198.51.100.187"}}, sipstage.SessionOptions{})
		require.NoError(t, err)
		_, err = limited.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@203.0.113.9:5060"})
		assert.ErrorIs(t, err, sipstage.ErrDialForbidden)
		_, err = limited.Dial(t.Context(), sipstage.DialRequest{Target: "echo-test@192.0.2.4"})
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument, "the dialer's parse error")

		s, _ := openDialSession(t, e)
		first, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:x@10.0.0.1"})
		require.NoError(t, err)
		_, err = s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:y@10.0.0.1"})
		assert.ErrorIs(t, err, sipstage.ErrMediaBusy, "one call with media per session")
		require.NoError(t, first.Hangup(t.Context()))
		<-first.Done()
		require.Len(t, dialer.dialogs, 1)
		require.NoError(t, s.Close())
		require.NoError(t, limited.Close())
	})
}
