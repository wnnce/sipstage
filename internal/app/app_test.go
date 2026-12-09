package app

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Shutting down must hang up answered calls before the SIP socket closes,
// otherwise the BYE cannot be sent.
func TestCloseHangsUpBeforeStoppingSIP(t *testing.T) {
	cfg, err := config.Parse(fmt.Appendf(nil, `
region: test
sip: {transports: [{transport: udp, listen: "127.0.0.1:0"}]}
media: {bind_ip: 127.0.0.1, port_min: 43000, port_max: 43999}
storage: {dir: %q}
`, t.TempDir()), func(string) (string, bool) { return "", false })
	require.NoError(t, err)

	caller := siptest.NewCaller(t)
	ctx, cancel := context.WithCancel(context.Background())
	a, err := Start(ctx, cfg, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	s, err := a.Engine.Open(t.Context(), engine.Principal{Name: "t", Numbers: []string{"*"}}, sipstage.SessionOptions{})
	require.NoError(t, err)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)

	type result struct {
		call *siptest.Call
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := caller.Invite(t.Context(), a.SIP.Addr(sipstage.TransportUDP), r.Number)
		done <- result{c, err}
	}()
	var incoming *sipstage.CallIncoming
	for e := range s.Events(t.Context(), 0) {
		if ev, ok := e.(*sipstage.CallIncoming); ok {
			incoming = ev
			break
		}
	}
	call, _ := s.Call(incoming.CallID)
	require.NoError(t, call.Answer(t.Context()))
	res := <-done
	require.NoError(t, res.err)

	cancel() // as on SIGTERM
	a.Close()
	select {
	case <-res.call.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the caller never received a BYE")
	}
}
