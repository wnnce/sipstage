package sip

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

type recordedReg struct {
	callID  string
	cseq    uint32
	contact string
	expires uint32
	route   string
	authed  bool
	aorTo   string
	aorFrom string
	reqURI  string
}

// testRegistrar is a minimal RFC 3261 registrar on UDP loopback that enforces
// Digest auth and optional Min-Expires (423).
type testRegistrar struct {
	addr       string
	user, pass string
	minExpires uint32

	mu   sync.Mutex
	reqs []recordedReg
}

func startTestRegistrar(t *testing.T, user, pass string, minExpires uint32) *testRegistrar {
	t.Helper()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("test-registrar"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ua.Close() })
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })

	tr := &testRegistrar{
		addr:       pc.LocalAddr().String(),
		user:       user,
		pass:       pass,
		minExpires: minExpires,
	}

	const realm, nonce = "example.com", "test-nonce-123"
	srv.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		auth := req.GetHeader("Authorization")
		if auth == nil || !verifyDigest(auth.Value(), "REGISTER", tr.user, tr.pass, realm, nonce) {
			res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
			res.AppendHeader(sip.NewHeader("WWW-Authenticate", fmt.Sprintf(`Digest realm=%q, nonce=%q, algorithm=MD5`, realm, nonce)))
			_ = tx.Respond(res)
			return
		}
		exp := parseHeaderSeconds(req.GetHeader("Expires"))
		if exp > 0 && exp < tr.minExpires {
			res := sip.NewResponseFromRequest(req, 423, "Interval Too Brief", nil)
			res.AppendHeader(sip.NewHeader("Min-Expires", strconv.FormatUint(uint64(tr.minExpires), 10)))
			_ = tx.Respond(res)
			return
		}

		rec := recordedReg{
			callID:  callID(req),
			expires: exp,
			authed:  true,
			reqURI:  req.Recipient.String(),
		}
		if c := req.CSeq(); c != nil {
			rec.cseq = c.SeqNo
		}
		if c := req.Contact(); c != nil {
			rec.contact = c.Address.String()
		}
		if r := req.Route(); r != nil {
			rec.route = r.Value()
		}
		if to := req.To(); to != nil {
			rec.aorTo = to.Address.String()
		}
		if from := req.From(); from != nil {
			rec.aorFrom = from.Address.String()
		}
		tr.mu.Lock()
		tr.reqs = append(tr.reqs, rec)
		tr.mu.Unlock()

		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		if c := req.Contact(); c != nil {
			cloned := sip.HeaderClone(c).(*sip.ContactHeader)
			if cloned.Params == nil {
				cloned.Params = sip.NewParams()
			}
			cloned.Params.Add("expires", strconv.FormatUint(uint64(exp), 10))
			res.AppendHeader(cloned)
		}
		expHdr := sip.ExpiresHeader(exp)
		res.AppendHeader(&expHdr)
		_ = tx.Respond(res)
	})

	go func() { _ = srv.ServeUDP(pc) }()
	return tr
}

func (tr *testRegistrar) snapshot() []recordedReg {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]recordedReg(nil), tr.reqs...)
}

func verifyDigest(hdr, method, user, pass, realm, nonce string) bool {
	params := make(map[string]string)
	rest := strings.TrimSpace(strings.TrimPrefix(hdr, "Digest"))
	for part := range strings.SplitSeq(rest, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		params[strings.ToLower(strings.TrimSpace(k))] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	if params["username"] != user || params["realm"] != realm || params["nonce"] != nonce {
		return false
	}
	ha1 := md5Hex(user + ":" + realm + ":" + pass)
	ha2 := md5Hex(method + ":" + params["uri"])
	want := md5Hex(ha1 + ":" + nonce + ":" + ha2)
	return params["response"] == want
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestRegisterTarget(t *testing.T) {
	s, err := New(Config{Transports: []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}}}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	got, err := s.RegisterTarget(sipstage.RegisterRequest{AOR: "sip:1001@pbx.example.com"})
	require.NoError(t, err)
	assert.Equal(t, port.DialTarget{Host: "pbx.example.com", Transport: "udp"}, got)

	got, err = s.RegisterTarget(sipstage.RegisterRequest{
		AOR:       "sip:1001@tenant.example.com",
		Registrar: "sip:reg.example.com:5060;transport=tcp",
	})
	require.NoError(t, err)
	assert.Equal(t, port.DialTarget{Host: "reg.example.com", Transport: "tcp"}, got)

	got, err = s.RegisterTarget(sipstage.RegisterRequest{
		AOR:       "sip:1001@tenant.example.com",
		Registrar: "sip:reg.example.com",
		Proxy:     "sip:198.51.100.10:5061;transport=tls",
	})
	require.NoError(t, err)
	assert.Equal(t, port.DialTarget{Host: "198.51.100.10", Transport: "tls"}, got)

	_, err = s.RegisterTarget(sipstage.RegisterRequest{AOR: "sip:pbx.example.com"})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = s.RegisterTarget(sipstage.RegisterRequest{AOR: "sip:1001@pbx.example.com", Expires: -time.Second})
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestRegisterAuth423RenewAndUnregister(t *testing.T) {
	regSrv := startTestRegistrar(t, "1001", "secret-pass", 2)

	s, err := New(Config{Transports: []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}}}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, s.Start(ctx, func(*Dialog) {}))

	renewed := make(chan time.Duration, 4)
	handle, res, err := s.Register(ctx, t.Context(), port.RegistrationOptions{
		ID:          "r_test1",
		ContactUser: "r_test1",
		Request: sipstage.RegisterRequest{
			AOR:      "sip:1001@pbx.example.com",
			Proxy:    "sip:" + regSrv.addr,
			Password: "secret-pass",
			Expires:  time.Second, // triggers 423 -> Min-Expires: 2
		},
		OnActive: func(expires time.Duration, _ time.Time) {
			renewed <- expires
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, res.Expires, "honored 423 Min-Expires")
	assert.Equal(t, "udp", res.Transport)

	// Wait for at least one automatic renewal.
	select {
	case exp := <-renewed:
		assert.Equal(t, 2*time.Second, exp)
	case <-time.After(3 * time.Second):
		t.Fatal("registration did not renew automatically")
	}

	require.NoError(t, handle.Unregister(t.Context()))
	<-handle.Done()

	reqs := regSrv.snapshot()
	require.GreaterOrEqual(t, len(reqs), 3, "initial + renewal + unregister")
	assert.Equal(t, reqs[0].callID, reqs[1].callID, "renewal reuses Call-ID")
	assert.Equal(t, reqs[0].callID, reqs[len(reqs)-1].callID, "unregister reuses Call-ID")
	assert.Greater(t, reqs[1].cseq, reqs[0].cseq, "CSeq increases on renewal")
	assert.Greater(t, reqs[len(reqs)-1].cseq, reqs[1].cseq, "CSeq increases on unregister")
	assert.Equal(t, uint32(0), reqs[len(reqs)-1].expires, "unregister sends Expires: 0")
	assert.Contains(t, reqs[0].contact, "r_test1@")
	assert.Contains(t, reqs[0].route, regSrv.addr)
	assert.Equal(t, "sip:1001@pbx.example.com", reqs[0].aorTo)
}
