// Package siptest provides a SIP caller with real RTP for loopback
// integration tests. It is test support code and is not used by sipd.
package siptest

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	diagoaudio "github.com/emiago/diago/audio"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Caller is a minimal UAC listening on 127.0.0.1.
type Caller struct {
	// MakeOffer builds the SDP offer for an RTP port. Defaults to Offer.
	MakeOffer func(rtpPort int) []byte
	// Headers are added to every INVITE.
	Headers []sip.Header

	t         testing.TB
	transport string
	client    *sipgo.Client
	dialogs   *sipgo.DialogClientCache
	addr      netip.AddrPort
}

// NewCaller starts a UDP caller that lives until the test ends.
func NewCaller(t testing.TB) *Caller { return NewCallerOver(t, sipstage.TransportUDP, nil) }

// NewCallerOver starts a caller that places calls over transport and listens
// on it for requests from the platform. certs is required for TLS.
func NewCallerOver(t testing.TB, transport string, certs *TLS) *Caller {
	t.Helper()
	opts := []sipgo.UserAgentOption{sipgo.WithUserAgent("siptest")}
	if certs != nil {
		opts = append(opts, sipgo.WithUserAgenTLSConfig(certs.Client))
	}
	ua, err := sipgo.NewUA(opts...)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	addr, serve, closeFn := listen(t, srv, transport, certs)
	client, err := sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(int(addr.Port())))
	if err != nil {
		t.Fatal(err)
	}
	contact := sip.ContactHeader{Address: sip.Uri{User: "caller", Host: "127.0.0.1", Port: int(addr.Port())}}
	if transport != sipstage.TransportUDP {
		contact.Address.UriParams = sip.NewParams()
		contact.Address.UriParams.Add("transport", transport)
	}
	c := &Caller{t: t, transport: transport, client: client, dialogs: sipgo.NewDialogClientCache(client, contact), addr: addr}

	srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		if err := c.dialogs.ReadBye(req, tx); err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "No Dialog", nil))
		}
	})
	go func() { _ = serve() }()
	t.Cleanup(func() {
		_ = closeFn()
		_ = ua.Close()
	})
	return c
}

// listen opens the caller's socket on 127.0.0.1.
func listen(t testing.TB, srv *sipgo.Server, transport string, certs *TLS) (netip.AddrPort, func() error, func() error) {
	var lc net.ListenConfig
	if transport == sipstage.TransportUDP {
		conn, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return conn.LocalAddr().(*net.UDPAddr).AddrPort(), func() error { return srv.ServeUDP(conn) }, conn.Close
	}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr).AddrPort()
	if transport == sipstage.TransportTLS {
		if certs == nil {
			t.Fatal("siptest: tls needs certificates")
		}
		tlsLn := tls.NewListener(ln, certs.Server)
		return addr, func() error { return srv.ServeTLS(tlsLn) }, ln.Close
	}
	return addr, func() error { return srv.ServeTCP(ln) }, ln.Close
}

// Call is an outgoing call with its RTP socket.
type Call struct {
	t      testing.TB
	dlg    *sipgo.DialogClientSession
	rtp    *net.UDPConn
	remote *net.UDPAddr

	mu        sync.Mutex
	responses []int
}

// ErrRejected wraps a non-2xx final response.
var ErrRejected = errors.New("siptest: call rejected")

// Invite calls number at target and waits for the final response. On a
// non-2xx response it returns the call (for Responses) and an error wrapping
// ErrRejected that names the code.
func (c *Caller) Invite(ctx context.Context, target netip.AddrPort, number string) (*Call, error) {
	sock, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	c.t.Cleanup(func() { _ = sock.Close() })

	uri := sip.Uri{User: number, Host: target.Addr().String(), Port: int(target.Port())}
	if c.transport != sipstage.TransportUDP {
		uri.UriParams = sip.NewParams()
		uri.UriParams.Add("transport", c.transport)
	}
	makeOffer := c.MakeOffer
	if makeOffer == nil {
		makeOffer = Offer
	}
	offer := makeOffer(sock.LocalAddr().(*net.UDPAddr).Port)
	headers := append([]sip.Header{sip.NewHeader("Content-Type", "application/sdp")}, c.Headers...)
	dlg, err := c.dialogs.Invite(ctx, uri, offer, headers...)
	if err != nil {
		return nil, fmt.Errorf("siptest: invite: %w", err)
	}
	call := &Call{t: c.t, dlg: dlg, rtp: sock}
	err = dlg.WaitAnswer(ctx, sipgo.AnswerOptions{OnResponse: func(res *sip.Response) error {
		call.mu.Lock()
		defer call.mu.Unlock()
		call.responses = append(call.responses, res.StatusCode)
		return nil
	}})
	var rejected *sipgo.ErrDialogResponse
	if errors.As(err, &rejected) {
		call.recordFinal(rejected.Res.StatusCode)
		return call, fmt.Errorf("%w: %d", ErrRejected, rejected.Res.StatusCode)
	}
	if err != nil {
		return call, fmt.Errorf("siptest: wait answer: %w", err)
	}
	call.recordFinal(dlg.InviteResponse.StatusCode)
	if err := dlg.Ack(ctx); err != nil {
		return call, fmt.Errorf("siptest: ack: %w", err)
	}
	call.remote, err = mediaAddr(dlg.InviteResponse.Body())
	return call, err
}

// recordFinal adds the final status unless OnResponse already saw it.
func (c *Call) recordFinal(code int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.responses); n == 0 || c.responses[n-1] != code {
		c.responses = append(c.responses, code)
	}
}

// Responses returns the status codes received for the INVITE, in order.
func (c *Call) Responses() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.responses...)
}

// Offer is the SDP offer the call was placed with.
func (c *Call) Offer() []byte { return c.dlg.InviteRequest.Body() }

// Reinvite sends a re-INVITE with sdp, acknowledges a 2xx and returns the
// final status and body.
func (c *Call) Reinvite(ctx context.Context, sdp []byte) (int, []byte, error) {
	req := sip.NewRequest(sip.INVITE, c.remoteTarget())
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(sdp)
	res, err := c.dlg.Do(ctx, req)
	if err != nil {
		return 0, nil, fmt.Errorf("siptest: re-INVITE: %w", err)
	}
	if res.IsSuccess() {
		// The dialog fills in From, To, Call-ID and the CSeq of the re-INVITE.
		if err := c.dlg.WriteRequest(sip.NewRequest(sip.ACK, c.remoteTarget())); err != nil {
			return res.StatusCode, res.Body(), fmt.Errorf("siptest: ack re-INVITE: %w", err)
		}
	}
	return res.StatusCode, res.Body(), nil
}

// Update sends an UPDATE without SDP (a session refresh) and returns the status.
func (c *Call) Update(ctx context.Context) (int, error) {
	res, err := c.dlg.Do(ctx, sip.NewRequest(sip.UPDATE, c.remoteTarget()))
	if err != nil {
		return 0, fmt.Errorf("siptest: UPDATE: %w", err)
	}
	return res.StatusCode, nil
}

// remoteTarget is the Contact of the answer.
func (c *Call) remoteTarget() sip.Uri {
	return *c.dlg.InviteResponse.Contact().Address.Clone()
}

// Bye hangs up.
func (c *Call) Bye(ctx context.Context) error { return c.dlg.Bye(ctx) }

// Done is closed when the dialog ends, e.g. after a BYE from the platform.
func (c *Call) Done() <-chan struct{} { return c.dlg.Context().Done() }

// SendTone sends frames of a tone as PCMA at 20 ms intervals.
func (c *Call) SendTone(frames int, amplitude int16) {
	samples := audio.Tone(440, audio.FrameDuration, audio.Rate8k, amplitude)
	pcm := audio.EncodePCM16LE(nil, samples)
	payload := make([]byte, len(samples))
	_, _ = diagoaudio.EncodeAlawTo(payload, pcm)
	for i := range frames {
		pkt := rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: uint16(i), Timestamp: uint32(i * 160), SSRC: 7},
			Payload: payload,
		}
		raw, _ := pkt.Marshal()
		if _, err := c.rtp.WriteToUDP(raw, c.remote); err != nil {
			c.t.Errorf("siptest: send rtp: %v", err)
			return
		}
		time.Sleep(audio.FrameDuration)
	}
}

// Receive collects RTP packets for d and returns them with their decoded level.
func (c *Call) Receive(d time.Duration) (packets int, levelDBFS float64) {
	buf := make([]byte, 1500)
	var samples []int16
	_ = c.rtp.SetReadDeadline(time.Now().Add(d))
	for {
		n, err := c.rtp.Read(buf)
		if err != nil {
			return packets, audio.DBFS(samples)
		}
		var p rtp.Packet
		if p.Unmarshal(buf[:n]) != nil {
			continue
		}
		packets++
		pcm := make([]byte, 2*len(p.Payload))
		_, _ = diagoaudio.DecodeAlawTo(pcm, p.Payload)
		samples = audio.DecodePCM16LE(samples, pcm)
	}
}

// Offer returns an SDP offer shaped like the one a typical carrier SBC sends.
func Offer(rtpPort int) []byte {
	lines := []string{
		"v=0", "o=- 1 1 IN IP4 127.0.0.1", "s=-", "c=IN IP4 127.0.0.1", "t=0 0",
		fmt.Sprintf("m=audio %d RTP/AVP 8 0 18 9 101", rtpPort),
		"a=rtpmap:8 PCMA/8000", "a=rtpmap:0 PCMU/8000", "a=rtpmap:18 G729/8000", "a=rtpmap:9 G722/8000",
		"a=rtpmap:101 telephone-event/8000", "a=fmtp:101 0-16",
		fmt.Sprintf("a=rtcp:%d", rtpPort+1), "a=rtcp-mux", "a=ptime:20", "a=sendrecv",
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// OfferSRTP is Offer with SDES-SRTP (RTP/SAVP and a crypto key). The caller
// cannot encrypt RTP, so it is for testing negotiation only.
func OfferSRTP(rtpPort int) []byte {
	const key = "WVNfX19zZW1jdGwgKCkgewkyMjA7fQp9CnVubGVz" // 30 bytes, base64
	offer := strings.Replace(string(Offer(rtpPort)), " RTP/AVP ", " RTP/SAVP ", 1)
	return []byte(offer + "a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + key + "\r\n")
}

// mediaAddr extracts the connection address and audio port from an SDP.
func mediaAddr(sdp []byte) (*net.UDPAddr, error) {
	var ip net.IP
	port := 0
	for line := range strings.Lines(string(sdp)) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "c=IN IP4 "); ok {
			ip = net.ParseIP(rest)
		}
		if rest, ok := strings.CutPrefix(line, "m=audio "); ok {
			port, _ = strconv.Atoi(strings.Fields(rest)[0])
		}
	}
	if ip == nil || port == 0 {
		return nil, fmt.Errorf("siptest: no media address in answer:\n%s", sdp)
	}
	return &net.UDPAddr{IP: ip, Port: port}, nil
}
