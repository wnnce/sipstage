package local_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

// connect has session b call session a and returns both ends, answered.
func connect(t *testing.T, p *local.Platform, opts sipstage.SessionOptions) (in, out sipstage.Call, aEvents, bEvents *eventLog) {
	t.Helper()
	a, aEvents, number := openSession(t, p, opts)
	b, err := p.Open(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents = eventStream(t, b)
	out, err = b.Dial(t.Context(), sipstage.DialRequest{Target: "sip:" + number + "@" + p.SIPAddr(sipstage.TransportUDP).String()})
	require.NoError(t, err)
	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, _ = a.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))
	waitFor(t, bEvents, sipstage.KindCallAnswered)
	return in, out, aEvents, bEvents
}

// dtmfs waits for n DTMF events of kind and returns them.
func dtmfs(t *testing.T, events *eventLog, kind string, n int) []*sipstage.MediaDTMF {
	t.Helper()
	var got []*sipstage.MediaDTMF
	require.Eventually(t, func() bool {
		got = got[:0]
		for _, e := range events.all() {
			if e.Kind() == kind {
				got = append(got, e.(*sipstage.MediaDTMF))
			}
		}
		return len(got) == n
	}, 5*time.Second, 10*time.Millisecond, "waiting for %d %s", n, kind)
	return got
}

func digitsOf(events []*sipstage.MediaDTMF) string {
	s := ""
	for _, e := range events {
		s += e.Digit
	}
	return s
}

func TestDTMFBothMethods(t *testing.T) {
	p := startPlatform(t)
	in, out, aEvents, bEvents := connect(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})

	require.NoError(t, out.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "12#", Duration: 60 * time.Millisecond, Gap: 40 * time.Millisecond}))
	received := dtmfs(t, aEvents, sipstage.KindMediaDTMFRx, 3)
	assert.Equal(t, "12#", digitsOf(received))
	assert.Equal(t, sipstage.DTMFRFC4733, received[0].Method)
	assert.Equal(t, 60*time.Millisecond, received[0].Duration)
	sent := dtmfs(t, bEvents, sipstage.KindMediaDTMFTx, 3)
	assert.Equal(t, "12#", digitsOf(sent))
	assert.Less(t, sent[0].At, sent[1].At)

	require.NoError(t, in.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "9a", Method: sipstage.DTMFInfo, Gap: 10 * time.Millisecond}))
	received = dtmfs(t, bEvents, sipstage.KindMediaDTMFRx, 2)
	assert.Equal(t, "9A", digitsOf(received))
	assert.Equal(t, sipstage.DTMFInfo, received[0].Method)
	assert.Equal(t, 100*time.Millisecond, received[0].Duration)
	sent = dtmfs(t, aEvents, sipstage.KindMediaDTMFTx, 2)
	assert.Empty(t, sent[0].Error)

	assert.ErrorIs(t, out.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "5x"}), sipstage.ErrInvalidArgument)
	assert.ErrorIs(t, out.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "5", Method: "inband"}), sipstage.ErrInvalidArgument)
	st := lastStats(aEvents)
	assert.Zero(t, st.RxLost, "event packets are not mistaken for loss")
}

// SIP INFO also works from the caller's side of the dialog, which sends it
// to the callee's Contact.
func TestDTMFInfoFromCaller(t *testing.T) {
	p := startPlatform(t)
	_, out, aEvents, bEvents := connect(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})

	require.NoError(t, out.SendDTMF(t.Context(), sipstage.DTMFRequest{Digits: "*0", Method: sipstage.DTMFInfo, Gap: 10 * time.Millisecond}))
	received := dtmfs(t, aEvents, sipstage.KindMediaDTMFRx, 2)
	assert.Equal(t, "*0", digitsOf(received))
	assert.Equal(t, sipstage.DTMFInfo, received[0].Method)
	sent := dtmfs(t, bEvents, sipstage.KindMediaDTMFTx, 2)
	assert.Empty(t, sent[0].Error)
	assert.Empty(t, sent[1].Error)
}
