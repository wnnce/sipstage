package engine

import (
	"math/big"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func onlyCall(t *testing.T, s *Session) *Call {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.calls, 1)
	for _, c := range s.calls {
		return c
	}
	return nil
}

func TestReserveRandomAndSpecific(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), Principal{Name: "p", Numbers: []string{"9*", "5550100"}}, sipstage.SessionOptions{})
		require.NoError(t, err)

		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		assert.Regexp(t, regexp.MustCompile(`^9\d{10}$`), r.Number)
		assert.Equal(t, time.Now().Add(2*time.Minute), r.ExpiresAt)

		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{Number: "5550100", TTL: time.Hour})
		require.NoError(t, err)

		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{Number: "5550100"})
		assert.ErrorIs(t, err, sipstage.ErrNumberInUse)
		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{Number: "8001"})
		assert.ErrorIs(t, err, sipstage.ErrNumberForbidden)
		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{Number: "bad number"})
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

		require.NoError(t, s.Release(t.Context(), r.Number))
		assert.ErrorIs(t, s.Release(t.Context(), r.Number), sipstage.ErrNotFound)
	})
}

func TestRandomCollisionRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		seq := []int64{7, 7, 8}
		e.numbers.rand = func(*big.Int) (*big.Int, error) {
			v := seq[0]
			seq = seq[1:]
			return big.NewInt(v), nil
		}
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		a, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		b, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		assert.Equal(t, "90000000007", a.Number)
		assert.Equal(t, "90000000008", b.Number)
	})
}

func TestUnknownNumberGets404(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		d, returned := dial(e, "90000000001")
		<-returned
		responses, _, _ := d.snapshot()
		assert.Equal(t, []int{404}, responses)
		assert.Equal(t, uint64(1), e.Stats().UnexpectedCalls)
	})
}

func TestAnswerThenLocalHangup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		c := onlyCall(t, s)
		assert.Equal(t, sipstage.StateIncoming, c.State())
		assert.Equal(t, 1, c.Info().Attempt)

		require.NoError(t, c.Ring(t.Context()))
		time.Sleep(time.Second)
		require.NoError(t, c.Answer(t.Context()))
		assert.Equal(t, sipstage.StateAnswered, c.State())
		require.NoError(t, c.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k}))
		assert.ErrorIs(t, c.Reject(t.Context(), 486, "Busy"), sipstage.ErrInvalidState)

		time.Sleep(3 * time.Second)
		require.NoError(t, c.Hangup(t.Context()))
		<-returned

		responses, answered, byes := d.snapshot()
		assert.Equal(t, []int{180}, responses)
		assert.True(t, answered)
		assert.Equal(t, 1, byes)
		assert.True(t, media.medias[0].closed)
		assert.Equal(t, 1, media.medias[0].sent)
		assert.ErrorIs(t, c.Ring(t.Context()), sipstage.ErrCallEnded)

		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, []string{
			sipstage.KindNumberReserved, sipstage.KindCallIncoming, sipstage.KindCallAnswered,
			sipstage.KindCallEnded, sipstage.KindNumberReleased,
		}, kinds(got))
		ended := got[3].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)
		assert.Equal(t, 3*time.Second, ended.Duration)
		assert.Equal(t, uint64(7), ended.Stats.RxPackets)
		assert.Equal(t, time.Second, got[2].Header().At, "answered one second into the session")
		for i, ev := range got {
			assert.Equal(t, uint64(i+1), ev.Header().Seq)
		}
	})
}

func TestRemoteHangupSendsNoBye(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		require.NoError(t, onlyCall(t, s).Answer(t.Context()))
		d.end() // remote BYE
		<-returned

		_, _, byes := d.snapshot()
		assert.Zero(t, byes)
		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, sipstage.CauseRemoteHangup, got[3].(*sipstage.CallEnded).Cause)
	})
}

func TestRemoteCancelBeforeAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		d.end() // CANCEL
		<-returned

		responses, _, _ := d.snapshot()
		assert.Empty(t, responses, "the transaction layer answers CANCEL; the engine sends nothing")
		require.NoError(t, s.Close())
		assert.Equal(t, sipstage.CauseRemoteCancel, (<-events)[2].(*sipstage.CallEnded).Cause)
	})
}

func TestUnattendedCallIsRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{
			Unattended: sipstage.UnattendedPolicy{After: 2 * time.Second, Code: 486},
		})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		<-returned
		responses, _, _ := d.snapshot()
		assert.Equal(t, []int{486}, responses)

		require.NoError(t, s.Close())
		ended := (<-events)[2].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseUnattended, ended.Cause)
		assert.Equal(t, 486, ended.Code)
		assert.Equal(t, 2*time.Second, ended.At)
	})
}

func TestRejectAndSecondAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{MaxCalls: 2})
		require.NoError(t, err)

		d1, returned := dial(e, r.Number)
		synctest.Wait()
		c1 := onlyCall(t, s)
		assert.ErrorIs(t, c1.Reject(t.Context(), 200, "OK"), sipstage.ErrInvalidArgument)
		require.NoError(t, c1.Reject(t.Context(), 503, "Service Unavailable"))
		<-returned
		responses, _, _ := d1.snapshot()
		assert.Equal(t, []int{503}, responses)

		// The second attempt uses up MaxCalls; a third one is unexpected.
		_, returned = dial(e, r.Number)
		synctest.Wait()
		_, third := dial(e, r.Number)
		<-third
		assert.Equal(t, uint64(1), e.Stats().UnexpectedCalls)
		require.NoError(t, s.Close())
		<-returned
	})
}

func TestOnlyOneCallPerSessionHasMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		dial(e, r.Number)
		synctest.Wait()
		first := onlyCall(t, s)
		require.NoError(t, first.Answer(t.Context()))

		dial(e, r.Number)
		synctest.Wait()
		var second *Call
		s.mu.Lock()
		for _, c := range s.calls {
			if c != first {
				second = c
			}
		}
		s.mu.Unlock()
		assert.ErrorIs(t, second.Answer(t.Context()), sipstage.ErrMediaBusy)

		mc, ok := s.MediaCall()
		require.True(t, ok)
		assert.Same(t, first, mc)
		require.NoError(t, s.Close())
	})
}

func TestSessionCloseEndsCallsAndReleasesNumbers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		require.NoError(t, onlyCall(t, s).Answer(t.Context()))

		require.NoError(t, s.Close())
		<-returned
		_, _, byes := d.snapshot()
		assert.Equal(t, 1, byes)

		got := <-events
		assert.Equal(t, sipstage.CauseSessionClosed, got[3].(*sipstage.CallEnded).Cause)
		released := got[4].(*sipstage.NumberReleased)
		assert.Equal(t, sipstage.ReleaseClosed, released.Reason)
		_, ok := e.Session(s.ID())
		assert.False(t, ok)
		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{})
		assert.ErrorIs(t, err, sipstage.ErrSessionClosed)
	})
}

func TestNumbersExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{TTL: 10 * time.Second})
		require.NoError(t, err)

		time.Sleep(11 * time.Second)
		_, returned := dial(e, r.Number)
		<-returned
		assert.Equal(t, uint64(1), e.Stats().UnexpectedCalls)

		require.NoError(t, s.Close())
		got := <-events
		released := got[1].(*sipstage.NumberReleased)
		assert.Equal(t, sipstage.ReleaseExpired, released.Reason)
		assert.Equal(t, r.Number, released.Number)
	})
}

// A reservation that a later reserve finds expired, before the expiry tick
// does, is reported all the same.
func TestNumbersExpiredWhileReservingAreReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		first, err := s.Reserve(t.Context(), sipstage.ReserveRequest{TTL: 9500 * time.Millisecond})
		require.NoError(t, err)

		time.Sleep(9600 * time.Millisecond) // expired, the next tick is at 10 s
		_, err = s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		require.NoError(t, s.Close())
		var expired []string
		for _, ev := range <-events {
			if r, ok := ev.(*sipstage.NumberReleased); ok && r.Reason == sipstage.ReleaseExpired {
				expired = append(expired, r.Number)
			}
		}
		assert.Equal(t, []string{first.Number}, expired)
	})
}

func TestMaxCallDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, func(c *Config) { c.Calls.MaxDuration = time.Minute })
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		_, returned := dial(e, r.Number)
		synctest.Wait()
		require.NoError(t, onlyCall(t, s).Answer(t.Context()))
		<-returned
		require.NoError(t, s.Close())
		ended := (<-events)[3].(*sipstage.CallEnded)
		assert.Equal(t, sipstage.CauseMaxDuration, ended.Cause)
		assert.Equal(t, time.Minute, ended.At)
	})
}

func TestShutdownEndsEverything(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		d, returned := dial(e, r.Number)
		synctest.Wait()

		e.Close()
		<-returned
		responses, _, _ := d.snapshot()
		assert.Equal(t, []int{480}, responses)
		assert.Equal(t, sipstage.CauseShutdown, (<-events)[2].(*sipstage.CallEnded).Cause)
		_, err = e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		assert.ErrorIs(t, err, sipstage.ErrSessionClosed)
	})
}

func TestMatchNumber(t *testing.T) {
	for _, tc := range []struct {
		pattern, value string
		want           bool
	}{
		{"*", "123", true},
		{"9*", "9123", true},
		{"9*", "8123", false},
		{"5550100", "5550100", true},
		{"555", "5550100", false},
		{"5550100", "555", false},
		{"10.*", "10.0.0.1", true},
		{"10.*", "100.0.0.1", false},
		{"198.51.100.187", "198.51.100.187", true},
		{"", "", true},
	} {
		t.Run(tc.pattern+"/"+tc.value, func(t *testing.T) {
			assert.Equal(t, tc.want, matchNumber(tc.pattern, tc.value))
		})
	}
}
