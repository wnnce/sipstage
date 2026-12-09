package engine

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestReofferInsideTheDialog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		events := collect(s)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		c := onlyCall(t, s)
		reoffer := d.reofferHandler()
		require.NotNil(t, reoffer, "the call registers a re-INVITE handler")

		_, err = reoffer("INVITE", []byte("offer"))
		require.ErrorIs(t, err, sipstage.ErrInvalidState, "no re-INVITE before the answer")

		require.NoError(t, c.Answer(t.Context()))
		answer, err := reoffer("INVITE", []byte("offer"))
		require.NoError(t, err)
		assert.Equal(t, "answer", string(answer))
		_, err = reoffer("UPDATE", []byte("hold"))
		require.Error(t, err)
		assert.Equal(t, sipstage.StateAnswered, c.State(), "a refused offer leaves the call up")

		require.NoError(t, c.Hangup(t.Context()))
		<-returned

		require.NoError(t, s.Close())
		var reoffers []*sipstage.CallReoffer
		for _, ev := range <-events {
			if ro, ok := ev.(*sipstage.CallReoffer); ok {
				reoffers = append(reoffers, ro)
			}
		}
		require.Len(t, reoffers, 3)
		assert.False(t, reoffers[0].Accepted)
		assert.True(t, reoffers[1].Accepted)
		assert.Equal(t, "UPDATE", reoffers[2].Method)
		assert.False(t, reoffers[2].Accepted)
		assert.Contains(t, reoffers[2].Reason, "hold")
	})
}
