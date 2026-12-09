package engine

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestHangupHeadersGoOnTheBye(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := testEngine(t, nil)
		s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
		require.NoError(t, err)
		r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
		require.NoError(t, err)

		d, returned := dial(e, r.Number)
		synctest.Wait()
		c := onlyCall(t, s)
		require.NoError(t, c.Answer(t.Context()))
		reason := sipstage.Header{Name: "Reason", Value: "Q.850;cause=16"}
		require.NoError(t, c.Hangup(t.Context(), reason))
		<-returned

		d.mu.Lock()
		assert.Equal(t, []sipstage.Header{reason}, d.byeHeaders)
		d.mu.Unlock()
		_, found := s.Call(c.ID())
		assert.False(t, found, "ended calls are forgotten so long sessions do not grow")
	})
}
