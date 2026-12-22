package sip

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestRawCallID(t *testing.T) {
	msg := "INVITE sip:9001@192.0.2.4 SIP/2.0\r\nVia: SIP/2.0/UDP x\r\nCall-ID: abc-123@host\r\nCSeq: 1 INVITE\r\n\r\nv=0\r\n"
	assert.Equal(t, "abc-123@host", rawCallID([]byte(msg)))
	assert.Equal(t, "short", rawCallID([]byte("BYE sip:x SIP/2.0\r\ni: short\r\n\r\n")), "compact form")
	assert.Empty(t, rawCallID([]byte("SIP/2.0 200 OK\r\n\r\nCall-ID: in-body\r\n")), "only headers count")
}

// fakeOwner owns the sockets bound to one local address.
type fakeOwner string

func (o fakeOwner) ownsSocket(_, laddr, _ string) bool { return string(o) == laddr }

func TestTraceRoutesByCallIDAndOwner(t *testing.T) {
	r := &traceRouter{dialogs: make(map[string][]traceSub)}
	mine := &traceBuffer{transport: "udp"}
	other := &traceBuffer{transport: "udp"}
	unregister := r.register("c1", fakeOwner("10.0.0.1:5060"), mine)
	r.register("c1", fakeOwner("10.0.0.2:5060"), other)

	r.SIPTraceRead("UDP", "10.0.0.1:5060", "203.0.113.5:5060", []byte("BYE sip:x SIP/2.0\r\nCall-ID: c1\r\n\r\n"))
	r.SIPTraceWrite("UDP", "10.0.0.1:5060", "203.0.113.5:5060", []byte("BYE sip:x SIP/2.0\r\nCall-ID: c2\r\n\r\n"))
	require.Len(t, mine.backlog, 1, "only messages with the dialog's Call-ID")
	assert.Equal(t, "rx", mine.backlog[0].Direction)
	assert.Equal(t, "udp", mine.backlog[0].Transport)
	assert.Equal(t, "203.0.113.5:5060", mine.backlog[0].Remote)
	assert.Empty(t, other.backlog, "a socket of another stack")

	unregister()
	r.SIPTraceRead("UDP", "10.0.0.1:5060", "203.0.113.5:5060", []byte("BYE sip:x SIP/2.0\r\nCall-ID: c1\r\n\r\n"))
	assert.Len(t, mine.backlog, 1, "nothing after unregister")
}

// A dialog nobody traces leaves the router and keeps nothing; with no
// dialogs registered the router does not look at messages at all.
func TestTraceNilStopsTracing(t *testing.T) {
	r := &traceRouter{dialogs: make(map[string][]traceSub)}
	b := &traceBuffer{transport: "udp"}
	unregister := r.register("c1", fakeOwner("10.0.0.1:5060"), b)
	bye := []byte("BYE sip:x SIP/2.0\r\nCall-ID: c1\r\n\r\n")
	r.SIPTraceRead("UDP", "10.0.0.1:5060", "203.0.113.5:5060", bye)
	require.Len(t, b.backlog, 1, "buffered until the engine decides")

	b.Trace(nil)
	assert.Empty(t, b.backlog)
	assert.Zero(t, r.subs.Load())
	assert.Empty(t, r.dialogs)
	r.SIPTraceRead("UDP", "10.0.0.1:5060", "203.0.113.5:5060", bye)
	assert.Empty(t, b.backlog)

	unregister() // the dialog's own cleanup still runs; it is a no-op now
	assert.Zero(t, r.subs.Load())
}

func TestSIPMessagesSplitsStreamReads(t *testing.T) {
	trying := "SIP/2.0 100 Trying\r\nCall-ID: a\r\nContent-Length: 0\r\n\r\n"
	ok := "SIP/2.0 200 OK\r\nCall-ID: a\r\nl: 5\r\n\r\nv=0\r\n"
	partial := "SIP/2.0 180 Ringing\r\nCall-ID: a\r\n"
	got := slices.Collect(sipMessages([]byte("\r\n\r\n" + trying + ok + partial)))
	require.Len(t, got, 3, "keepalive skipped, two whole messages and a fragment")
	assert.Equal(t, trying, string(got[0]))
	assert.Equal(t, ok, string(got[1]), "compact Content-Length")
	assert.Equal(t, partial, string(got[2]))
	assert.Empty(t, slices.Collect(sipMessages([]byte("\r\n\r\n"))))
}

func TestSDPCodecs(t *testing.T) {
	assert.Empty(t, sdpCodecs(nil))
	assert.Equal(t, []string{"PCMA", "PCMU", "G729", "G722", "TELEPHONE-EVENT"}, sdpCodecs(siptest.Offer(30000)))
}

func listenOn(ts ...TransportConfig) Config { return Config{Transports: ts} }

func TestConfigValidate(t *testing.T) {
	udp := TransportConfig{Transport: "udp", Listen: "127.0.0.1:5060"}
	tls := TransportConfig{Transport: "tls", Listen: "127.0.0.1:5061", CertFile: "c.pem", KeyFile: "k.pem"}
	require.NoError(t, listenOn(udp).Validate())
	require.NoError(t, listenOn(udp, TransportConfig{Transport: "tcp", Listen: "127.0.0.1:5060"}, tls).Validate())
	require.NoError(t, Config{Transports: []TransportConfig{{Transport: "udp", Listen: "0.0.0.0:5060"}},
		PublicIP: netip.MustParseAddr("203.0.113.1")}.Validate())

	for name, bad := range map[string]Config{
		"no transport":       {},
		"bad address":        listenOn(TransportConfig{Transport: "udp", Listen: "5060"}),
		"unknown transport":  listenOn(TransportConfig{Transport: "sctp", Listen: "127.0.0.1:5060"}),
		"duplicate":          listenOn(udp, udp),
		"tls without cert":   listenOn(TransportConfig{Transport: "tls", Listen: "127.0.0.1:5061"}),
		"cert on udp":        listenOn(TransportConfig{Transport: "udp", Listen: "127.0.0.1:5060", CertFile: "c.pem"}),
		"public_ip required": listenOn(TransportConfig{Transport: "udp", Listen: "0.0.0.0:5060"}),
	} {
		assert.Error(t, bad.Validate(), name)
	}
}

func TestAllowedSources(t *testing.T) {
	s := &Server{cfg: Config{AllowedSources: []netip.Prefix{netip.MustParsePrefix("198.51.100.187/32"), netip.MustParsePrefix("10.0.0.0/8")}}}
	assert.True(t, s.allowed("198.51.100.187:5060"))
	assert.True(t, s.allowed("10.1.2.3:5080"))
	assert.False(t, s.allowed("203.0.113.26:5060"))
	assert.False(t, s.allowed("garbage"))
	assert.True(t, (&Server{}).allowed("203.0.113.26:5060"), "empty list allows everyone")
}

// A disallowed source gets no response at all.
func TestDisallowedSourceIsDropped(t *testing.T) {
	invites := 0
	s, err := New(Config{
		Transports:     []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}},
		AllowedSources: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, s.Start(ctx, func(*Dialog) { invites++ }))
	require.True(t, s.Ready())

	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(s.Addr("udp")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	invite := "INVITE sip:9001@" + s.Addr("udp").String() + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP " + conn.LocalAddr().String() + ";branch=z9hG4bK-drop\r\n" +
		"From: <sip:scanner@203.0.113.9>;tag=1\r\nTo: <sip:9001@example>\r\n" +
		"Call-ID: drop-test\r\nCSeq: 1 INVITE\r\nContact: <sip:scanner@" + conn.LocalAddr().String() + ">\r\n" +
		"Max-Forwards: 70\r\nContent-Length: 0\r\n\r\n"
	_, err = conn.Write([]byte(invite))
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1500))
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout(), "no response is sent")
	assert.Zero(t, invites)
	assert.Equal(t, uint64(1), s.Stats().Dropped)
}

// Start returns once the UDP socket is in the stack's pool, so a call placed
// right away sends from it instead of trying to bind the address again.
// Looking it up does not keep a reference.
func TestStartRegistersUDPSocket(t *testing.T) {
	s, err := New(Config{Transports: []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}}}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, s.Start(ctx, func(*Dialog) {}))

	pool := s.ua.TransportLayer().Pool("udp")
	laddr := s.Addr("udp").String()
	conn := peekConn(pool, laddr)
	require.NotNil(t, conn, "registered before Start returns")
	refs := conn.Ref(0)
	for range 10 {
		peekConn(pool, laddr)
	}
	assert.Equal(t, refs, conn.Ref(0), "peeking keeps no reference")
}

func TestTarget(t *testing.T) {
	s, err := New(Config{Transports: []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}}}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	for uri, want := range map[string]port.DialTarget{
		"sip:echo-test@198.51.100.187:5060;transport=udp":                 {Host: "198.51.100.187", Transport: "udp"},
		"sip:100@edge-sbc01.us-east.example.com":                          {Host: "edge-sbc01.us-east.example.com", Transport: "udp"},
		"sip:echo-test@edge-sbc01.us-east.example.com:5061;transport=TLS": {Host: "edge-sbc01.us-east.example.com", Transport: "tls"},
		"sip:100@10.0.0.1;lr;transport=tcp":                               {Host: "10.0.0.1", Transport: "tcp"},
		"sips:echo-test@10.0.0.1":                                         {Host: "10.0.0.1", Transport: "tls"},
	} {
		got, err := s.Target(uri, "")
		require.NoError(t, err, uri)
		assert.Equal(t, want, got, uri)
	}
	// Proxy overrides the next-hop host and transport while Target stays the Request-URI.
	got, err := s.Target("sip:100@pbx.example.com", "sip:198.51.100.10:5060;transport=tcp")
	require.NoError(t, err)
	assert.Equal(t, port.DialTarget{Host: "198.51.100.10", Transport: "tcp"}, got)

	_, route, transport, host, err := resolveRoute("sip:100@pbx.example.com", "sip:198.51.100.10:5060")
	require.NoError(t, err)
	require.NotNil(t, route)
	assert.True(t, route.UriParams.Has("lr"), "proxy Route header gets RFC 3261 loose routing")
	assert.Equal(t, "udp", transport)
	assert.Equal(t, "198.51.100.10", host)

	for _, bad := range []string{
		"tel:+8610", "echo-test@192.0.2.4", "sip:@10.0.0.1", "sip:100", "sip:100@10.0.0.1;transport=sctp",
		"sips:100@10.0.0.1;transport=udp",
	} {
		_, err := s.Target(bad, "")
		assert.ErrorIs(t, err, sipstage.ErrInvalidArgument, bad)
	}
	_, err = s.Target("sip:100@pbx.example.com", "http://198.51.100.10")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

	// From accepts bare user, user@domain, or full SIP URI.
	u, err := parseFrom("", "192.0.2.1")
	require.NoError(t, err)
	assert.Equal(t, "sip:sipstage@192.0.2.1", u.String())
	u, err = parseFrom("alice", "192.0.2.1")
	require.NoError(t, err)
	assert.Equal(t, "sip:alice@192.0.2.1", u.String())
	u, err = parseFrom("alice@pbx.example.com", "192.0.2.1")
	require.NoError(t, err)
	assert.Equal(t, "sip:alice@pbx.example.com", u.String())
	u, err = parseFrom("sips:alice@pbx.example.com:5061", "192.0.2.1")
	require.NoError(t, err)
	assert.Equal(t, "sips:alice@pbx.example.com:5061", u.String())
	_, err = parseFrom("alice@", "192.0.2.1")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestParseDTMF(t *testing.T) {
	for _, tc := range []struct {
		contentType, body string
		digit             rune
		duration          time.Duration
	}{
		{contentDTMFRelay, "Signal=5\r\nDuration=160\r\n", '5', 160 * time.Millisecond},
		{contentDTMFRelay, "signal= #\nduration=100", '#', 100 * time.Millisecond},
		{contentDTMFRelay, "Signal=11\r\n", '#', 0},
		{contentDTMFRelay, "Signal=a\r\nDuration=250\r\n", 'A', 250 * time.Millisecond},
		{contentDTMF, "*\r\n", '*', 0},
	} {
		digit, d, err := parseDTMF(tc.contentType, []byte(tc.body))
		require.NoError(t, err, tc.body)
		assert.Equal(t, tc.digit, digit, tc.body)
		assert.Equal(t, tc.duration, d, tc.body)
	}
	_, _, err := parseDTMF("application/media_control+xml", []byte("<x/>"))
	assert.ErrorIs(t, err, errNotDTMF)
	for _, body := range []string{"Signal=X\r\n", "Duration=100\r\n", "Signal=5\r\nDuration=-1\r\n", "Signal=99"} {
		_, _, err := parseDTMF(contentDTMFRelay, []byte(body))
		assert.Error(t, err, body)
	}
}

func TestTLSCertHotReload(t *testing.T) {
	first := siptest.NewTLS(t)
	second := siptest.NewTLS(t)

	cfg := TransportConfig{Transport: sipstage.TransportTLS, Listen: "127.0.0.1:0", CertFile: first.CertFile, KeyFile: first.KeyFile}
	tlsConf, err := cfg.serverTLS(slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NotNil(t, tlsConf.GetCertificate)

	got1, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	require.Equal(t, first.Server.Certificates[0].Certificate[0], got1.Certificate[0])

	// Replace cert and key files on disk and bump mtime.
	cert2, err := os.ReadFile(second.CertFile)
	require.NoError(t, err)
	key2, err := os.ReadFile(second.KeyFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(first.CertFile, cert2, 0o600))
	require.NoError(t, os.WriteFile(first.KeyFile, key2, 0o600))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(first.CertFile, future, future))
	require.NoError(t, os.Chtimes(first.KeyFile, future, future))

	got2, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	assert.Equal(t, second.Server.Certificates[0].Certificate[0], got2.Certificate[0], "new certificate is loaded without restart")

	// Corrupting the file keeps the last valid certificate instead of breaking handshakes.
	require.NoError(t, os.WriteFile(first.CertFile, []byte("not pem"), 0o600))
	later := future.Add(2 * time.Second)
	require.NoError(t, os.Chtimes(first.CertFile, later, later))
	got3, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	assert.Equal(t, second.Server.Certificates[0].Certificate[0], got3.Certificate[0], "invalid reload retains previous certificate")
}
