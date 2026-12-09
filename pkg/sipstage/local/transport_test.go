package local_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

// startPlatformAllTransports listens on UDP, TCP and TLS. The certificate
// is also the CA for servers the platform dials, so it can call itself.
func startPlatformAllTransports(t *testing.T) (*local.Platform, *siptest.TLS) {
	t.Helper()
	certs := siptest.NewTLS(t)
	p := startPlatformWith(t, fmt.Sprintf(`
  transports:
    - {transport: udp, listen: "127.0.0.1:0"}
    - {transport: tcp, listen: "127.0.0.1:0"}
    - {transport: tls, listen: "127.0.0.1:0", cert_file: %q, key_file: %q, ca_file: %q}`,
		certs.CertFile, certs.KeyFile, certs.CertFile))
	return p, certs
}

// traced returns the first traced message in direction dir starting with prefix.
func traced(events *eventLog, dir, prefix string) *sipstage.SIPMessage {
	for _, e := range events.all() {
		if m, ok := e.(*sipstage.SIPMessage); ok && m.Direction == dir && strings.HasPrefix(m.Message, prefix) {
			return m
		}
	}
	return nil
}

func TestInboundOverStreamTransports(t *testing.T) {
	for _, transport := range []string{sipstage.TransportTCP, sipstage.TransportTLS} {
		t.Run(transport, func(t *testing.T) {
			p, certs := startPlatformAllTransports(t)
			s, events, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioPCM8k, SIPTrace: true})

			caller := siptest.NewCallerOver(t, transport, certs)
			result := make(chan inviteResult, 1)
			go func() {
				c, err := caller.Invite(t.Context(), p.SIPAddr(transport), number)
				result <- inviteResult{c, err}
			}()

			incoming := waitFor(t, events, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
			assert.Equal(t, transport, incoming.Transport)
			call, ok := s.Call(incoming.CallID)
			require.True(t, ok)
			require.NoError(t, call.Answer(t.Context()))
			res := <-result
			require.NoError(t, res.err)

			// Media is RTP over UDP whatever the signalling transport.
			res.call.SendTone(10, 8000)
			require.Eventually(t, func() bool { return len(call.Audio()) > 0 }, 2*time.Second, 5*time.Millisecond)

			// The BYE goes to the caller's Contact over a new connection.
			require.NoError(t, call.Hangup(t.Context()))
			select {
			case <-res.call.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("caller did not receive BYE")
			}
			ended := waitFor(t, events, sipstage.KindCallEnded).(*sipstage.CallEnded)
			assert.Equal(t, sipstage.CauseLocalHangup, ended.Cause)

			via := "Via: SIP/2.0/" + strings.ToUpper(transport) + " "
			invite := traced(events, "rx", "INVITE ")
			require.NotNil(t, invite)
			assert.Equal(t, transport, invite.Transport)
			ok200 := traced(events, "tx", "SIP/2.0 200 OK")
			require.NotNil(t, ok200, "the answer is traced")
			assert.Contains(t, ok200.Message, ";transport="+transport+">", "Contact names the transport")
			bye := traced(events, "tx", "BYE ")
			require.NotNil(t, bye, "the BYE on its own connection is traced")
			assert.Contains(t, bye.Message, via)
			require.Eventually(t, func() bool { return traced(events, "rx", "SIP/2.0 200 OK") != nil },
				2*time.Second, 5*time.Millisecond, "the BYE's 200 is traced")
		})
	}
}

// The platform calls itself over TLS: the outbound side dials a TLS
// connection and verifies the certificate against its ca_file.
func TestPlatformCallsItselfOverTLS(t *testing.T) {
	p, _ := startPlatformAllTransports(t)
	a, aEvents, number := openSession(t, p, sipstage.SessionOptions{Audio: sipstage.AudioNone})
	b, err := p.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioPCM8k, SIPTrace: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	bEvents := eventStream(t, b)

	target := fmt.Sprintf("sip:%s@%s;transport=tls", number, p.SIPAddr(sipstage.TransportTLS))
	out, err := b.Dial(t.Context(), sipstage.DialRequest{Target: target})
	require.NoError(t, err)
	assert.Equal(t, sipstage.TransportTLS, out.Info().Transport)

	incoming := waitFor(t, aEvents, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	assert.Equal(t, sipstage.TransportTLS, incoming.Transport)
	in, _ := a.Call(incoming.CallID)
	require.NoError(t, in.Answer(t.Context()))
	waitFor(t, bEvents, sipstage.KindCallAnswered)

	require.NoError(t, out.Hangup(t.Context()))
	assert.Equal(t, sipstage.CauseRemoteHangup, waitFor(t, aEvents, sipstage.KindCallEnded).(*sipstage.CallEnded).Cause)
	assert.Equal(t, sipstage.CauseLocalHangup, waitFor(t, bEvents, sipstage.KindCallEnded).(*sipstage.CallEnded).Cause)
	invite := traced(bEvents, "tx", "INVITE ")
	require.NotNil(t, invite, "the outbound INVITE is traced")
	assert.Contains(t, invite.Message, "Via: SIP/2.0/TLS ")
}

func TestDialOverDisabledTransportIsInvalid(t *testing.T) {
	p := startPlatform(t) // UDP only
	s, err := p.Open(t.Context(), sipstage.SessionOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:9001@127.0.0.1:5061;transport=tls"})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}
