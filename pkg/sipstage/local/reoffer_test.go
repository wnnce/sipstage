package local_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// A session refresh or RFC 3264 hold/unhold keeps the call; an unsupported
// media change (such as switching profile) is refused with 488 and the call
// keeps going too. Before the fix a re-INVITE was taken for a new call.
func TestReofferInsideACall(t *testing.T) {
	p := startPlatform(t)
	s, events, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioPCM8k, SIPTrace: true})
	result := invite(t.Context(), siptest.NewCaller(t), p, number)
	incoming := waitFor(t, events, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	call, _ := s.Call(incoming.CallID)
	require.NoError(t, call.Answer(t.Context()))
	res := <-result
	require.NoError(t, res.err)

	code, body, err := res.call.Reinvite(t.Context(), res.call.Offer())
	require.NoError(t, err)
	assert.Equal(t, 200, code)
	assert.Contains(t, string(body), "m=audio ", "the answer is our SDP")

	hold := strings.Replace(string(res.call.Offer()), "a=sendrecv", "a=sendonly", 1)
	code, body, err = res.call.Reinvite(t.Context(), []byte(hold))
	require.NoError(t, err)
	assert.Equal(t, 200, code)
	assert.Contains(t, string(body), "a=recvonly", "hold is answered with recvonly")

	code, body, err = res.call.Reinvite(t.Context(), res.call.Offer())
	require.NoError(t, err)
	assert.Equal(t, 200, code)
	assert.Contains(t, string(body), "a=sendrecv", "unhold restores sendrecv")

	badProfile := strings.Replace(string(res.call.Offer()), "RTP/AVP", "RTP/SAVP", 1)
	code, _, err = res.call.Reinvite(t.Context(), []byte(badProfile))
	require.NoError(t, err)
	assert.Equal(t, 488, code)

	code, err = res.call.Update(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 200, code)

	// Still one call, still answered, media still flowing.
	assert.Equal(t, sipstage.StateAnswered, call.State())
	res.call.SendTone(5, 8000)
	require.Eventually(t, func() bool { return len(call.Audio()) > 0 }, 2*time.Second, 5*time.Millisecond)

	reason := sipstage.Header{Name: "Reason", Value: "Q.850;cause=16"}
	require.NoError(t, call.Hangup(t.Context(), reason))
	select {
	case <-res.call.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not receive BYE")
	}
	waitFor(t, events, sipstage.KindCallEnded)

	var reoffers []*sipstage.CallReoffer
	incomings := 0
	for _, e := range events.all() {
		switch ev := e.(type) {
		case *sipstage.CallReoffer:
			reoffers = append(reoffers, ev)
		case *sipstage.CallIncoming:
			incomings++
		}
	}
	assert.Equal(t, 1, incomings, "a re-INVITE is not a new call")
	require.Len(t, reoffers, 4, "UPDATE without SDP is a plain refresh")
	assert.True(t, reoffers[0].Accepted)
	assert.True(t, reoffers[1].Accepted)
	assert.Equal(t, "sendonly", reoffers[1].Direction)
	assert.True(t, reoffers[2].Accepted)
	assert.Equal(t, "sendrecv", reoffers[2].Direction)
	assert.False(t, reoffers[3].Accepted)
	assert.Contains(t, reoffers[3].Reason, "profile")
	bye := traced(events, "tx", "BYE ")
	require.NotNil(t, bye)
	assert.Contains(t, bye.Message, "Reason: Q.850;cause=16", "hangup headers go on the BYE")
}
