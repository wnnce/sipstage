package siptest

import (
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/require"
)

// Registrar is a minimal UDP loopback SIP registrar for integration tests.
type Registrar struct {
	Addr string

	mu           sync.Mutex
	unregistered chan struct{}
	registered   int
}

// NewRegistrar starts a UDP loopback registrar that accepts REGISTER requests
// with 200 OK and notifies Unregistered when Expires: 0 arrives.
func NewRegistrar(t *testing.T) *Registrar {
	t.Helper()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("siptest-registrar"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ua.Close() })
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })

	r := &Registrar{
		Addr:         pc.LocalAddr().String(),
		unregistered: make(chan struct{}, 4),
	}
	srv.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		if h := req.GetHeader("Expires"); h != nil {
			res.AppendHeader(sip.NewHeader("Expires", h.Value()))
			if n, err := strconv.Atoi(h.Value()); err == nil && n == 0 {
				select {
				case r.unregistered <- struct{}{}:
				default:
				}
			} else {
				r.mu.Lock()
				r.registered++
				r.mu.Unlock()
			}
		}
		_ = tx.Respond(res)
	})
	go func() { _ = srv.ServeUDP(pc) }()
	return r
}

// Unregistered receives a signal each time the registrar gets Expires: 0.
func (r *Registrar) Unregistered() <-chan struct{} { return r.unregistered }
