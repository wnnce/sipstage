package engine

import (
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// While the 200 OK waits for its ACK the call loop stays free: a hangup ends
// the call at once, and the BYE follows the ACK, once.
func TestHangupWhileTheAnswerWaitsForItsACK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		d := newFakeDialog(r.Number)
		d.ack = make(chan struct{})
		_, returned := dialWith(e, d)
		synctest.Wait()
		call := onlyCall(t, s)

		answered := make(chan error, 1)
		go func() { answered <- call.Answer(t.Context()) }()
		synctest.Wait()
		assert.Equal(t, sipstage.StateRinging, call.State(), "no ACK yet")

		require.NoError(t, call.Hangup(t.Context()), "the loop is not blocked by the 200 OK")
		<-call.Done()
		_, _, byes := d.snapshot()
		assert.Zero(t, byes, "no BYE before the ACK")
		assert.True(t, media.medias[0].closed)

		close(d.ack)
		assert.ErrorIs(t, <-answered, sipstage.ErrCallEnded)
		<-returned
		_, _, byes = d.snapshot()
		assert.Equal(t, 1, byes, "the BYE follows the ACK")

		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, []string{sipstage.KindCallIncoming, sipstage.KindCallEnded, sipstage.KindNumberReleased}, kinds(got[1:]))
		assert.Equal(t, sipstage.CauseLocalHangup, got[2].(*sipstage.CallEnded).Cause)
	})
}

// A final response waits for its ACK off the loop: the call ends at once,
// and HandleInvite returns once the response is done.
func TestRejectDoesNotWaitForTheACK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)
		d := newFakeDialog(r.Number)
		d.finalAck = make(chan struct{})
		_, returned := dialWith(e, d)
		synctest.Wait()
		call := onlyCall(t, s)

		require.NoError(t, call.Reject(t.Context(), 486, "Busy Here"))
		<-call.Done()
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("HandleInvite returned while the response was still in progress")
		default:
		}
		close(d.finalAck)
		<-returned
		responses, _, _ := d.snapshot()
		assert.Equal(t, []int{486}, responses)
		require.NoError(t, s.Close())
	})
}

// blockingObserver records what it observes once let go.
type blockingObserver struct {
	release chan struct{}
	kinds   []string
}

func (o *blockingObserver) Observe(_, _ string, e sipstage.Event) {
	<-o.release
	o.kinds = append(o.kinds, e.Kind())
}

// A slow observer holds up nobody: events queue in order, and once the
// backlog is full the rest are dropped and counted.
func TestObserverDoesNotHoldUpEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := &blockingObserver{release: make(chan struct{})}
		e, err := New(t.Context(), Config{Numbers: DefaultNumbersConfig(), Calls: DefaultCallsConfig()},
			Deps{Media: &fakeMediaFactory{}, Observer: o, Logger: slog.New(slog.DiscardHandler)})
		require.NoError(t, err)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)

		for range observerQueue + 10 {
			s.emit(&sipstage.MediaStats{})
		}
		synctest.Wait() // the observer has taken one event and blocks on it
		assert.Equal(t, uint64(9), e.Stats().ObserverDropped, "one in the observer's hands, a full queue, nine dropped")

		close(o.release)
		require.NoError(t, s.Close())
		e.Close()
		assert.Len(t, o.kinds, observerQueue+1, "the one it held and the full queue, in order, nothing after close")
	})
}
