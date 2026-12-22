package local_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Registering with an external registrar routes inbound INVITEs addressed to
// the registered Contact directly to the session, without Reserve, and closing
// the session deregisters cleanly.
func TestSessionRegistrationRoutesInboundCalls(t *testing.T) {
	regSrv := siptest.NewRegistrar(t)

	p := startPlatform(t)
	s, err := p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	events := eventStream(t, s)

	reg, err := s.Register(t.Context(), sipstage.RegisterRequest{
		AOR:     "sip:2001@pbx.example.com",
		Proxy:   "sip:" + regSrv.Addr,
		Expires: 30 * time.Second,
	})
	require.NoError(t, err)
	active := waitFor(t, events, sipstage.KindRegistrationActive).(*sipstage.RegistrationActive)
	assert.Equal(t, reg.ID, active.ID)
	assert.Equal(t, reg.ContactUser, active.ContactUser)

	// Inbound INVITE to the registered contact user routes to this session.
	caller := siptest.NewCaller(t)
	resCh := invite(t.Context(), caller, p, reg.ContactUser)
	incoming := waitFor(t, events, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	in, ok := s.Call(incoming.CallID)
	require.True(t, ok)
	require.NoError(t, in.Answer(t.Context()))
	res := <-resCh
	require.NoError(t, res.err)
	require.NoError(t, in.Hangup(t.Context()))
	waitFor(t, events, sipstage.KindCallEnded)

	// Closing the session automatically sends REGISTER with Expires: 0.
	require.NoError(t, s.Close())
	select {
	case <-regSrv.Unregistered():
	case <-time.After(3 * time.Second):
		t.Fatal("session close did not send Expires: 0 deregistration")
	}

	// Ensure registration.ended was emitted before the log closed.
	var sawEnded bool
	for e := range s.Events(context.Background(), 0) {
		if end, ok := e.(*sipstage.RegistrationEnded); ok && end.ID == reg.ID {
			sawEnded = true
			assert.Equal(t, sipstage.ReleaseClosed, end.Reason)
		}
	}
	assert.True(t, sawEnded, "registration.ended event emitted on session close")
}
