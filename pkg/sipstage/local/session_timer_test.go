package local_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// UAC proposes a Session-Expires below UAS's Min-SE, receives 422, retries
// with the bumped interval, establishes the call, and exchanges an RFC 4028
// UPDATE refresh automatically.
func TestSessionTimer422NegotiationAndRefresh(t *testing.T) {
	uacPlat := startPlatformWith(t, `{transports: [{transport: udp, listen: "127.0.0.1:0"}], session_expires: 2s, min_se: 2s}`)
	uasPlat := startPlatformWith(t, `{transports: [{transport: udp, listen: "127.0.0.1:0"}], session_expires: 4s, min_se: 4s}`)

	callee, calleeEvents, number := openSession(t, uasPlat, sipstage.SessionOptions{
		Audio:    sipstage.AudioNone,
		SIPTrace: true,
	})
	caller, err := uacPlat.Open(t.Context(), sipstage.SessionOptions{
		Audio:    sipstage.AudioNone,
		SIPTrace: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	callerEvents := eventStream(t, caller)

	out, err := caller.Dial(t.Context(), sipstage.DialRequest{
		Target: "sip:" + number + "@" + uasPlat.SIPAddr(sipstage.TransportUDP).String(),
	})
	require.NoError(t, err)

	incoming := waitFor(t, calleeEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, _ := callee.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))
	waitFor(t, callerEvents, sipstage.KindCallAnswered)

	// Wait for the automatic RFC 4028 refresh (at 4s / 2 = 2s).
	require.Eventually(t, func() bool {
		return traced(calleeEvents, "tx", "UPDATE ") != nil || traced(callerEvents, "tx", "UPDATE ") != nil
	}, 4*time.Second, 25*time.Millisecond, "automatic RFC 4028 UPDATE refresh was sent")

	// Verify 422 was negotiated on the UAC side before the call was answered.
	assert.NotNil(t, traced(callerEvents, "rx", "SIP/2.0 422"), "422 retry occurred transparently")

	require.NoError(t, out.Hangup(t.Context()))
	waitFor(t, calleeEvents, sipstage.KindCallEnded)
	waitFor(t, callerEvents, sipstage.KindCallEnded)
}
