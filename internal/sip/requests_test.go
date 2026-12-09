package sip

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startUDP starts a server on a loopback UDP port and counts the INVITEs
// handed to the engine.
func startUDP(t *testing.T) (*Server, *atomic.Int32) {
	t.Helper()
	s, err := New(Config{Transports: []TransportConfig{{Transport: "udp", Listen: "127.0.0.1:0"}}}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	invites := new(atomic.Int32)
	require.NoError(t, s.Start(ctx, func(*Dialog) { invites.Add(1) }))
	return s, invites
}

// exchange sends one request over UDP and returns the status line of the
// first response.
func exchange(t *testing.T, s *Server, method, toTag, extra string) string {
	t.Helper()
	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(s.Addr("udp")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	local := conn.LocalAddr().String()
	to := "<sip:9001@example.com>"
	if toTag != "" {
		to += ";tag=" + toTag
	}
	req := method + " sip:9001@" + s.Addr("udp").String() + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP " + local + ";branch=z9hG4bK-" + strings.ToLower(method) + "\r\n" +
		"From: <sip:probe@example.com>;tag=f1\r\nTo: " + to + "\r\n" +
		"Call-ID: " + strings.ToLower(method) + "-test\r\nCSeq: 2 " + method + "\r\n" +
		"Contact: <sip:probe@" + local + ">\r\nMax-Forwards: 70\r\n" + extra +
		"Content-Length: 0\r\n\r\n"
	_, err = conn.Write([]byte(req))
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 2048)
	for {
		n, err := conn.Read(buf)
		require.NoError(t, err, "no response to %s", method)
		line, _, _ := strings.Cut(string(buf[:n]), "\r\n")
		if !strings.HasPrefix(line, "SIP/2.0 1") { // skip provisional responses
			return line
		}
	}
}

// Requests outside any dialog, or of methods the platform does not handle,
// get a clear final response and never reach the engine.
func TestOutOfDialogRequests(t *testing.T) {
	for _, tc := range []struct {
		name, method, toTag string
		want                string
		stray               uint64
	}{
		{name: "options answers keepalives", method: "OPTIONS", want: "SIP/2.0 200 OK"},
		{name: "unsupported method", method: "SUBSCRIBE", want: "SIP/2.0 405 Method Not Allowed"},
		{name: "bye without dialog", method: "BYE", toTag: "t1", want: "SIP/2.0 481 Call/Transaction Does Not Exist", stray: 1},
		{name: "info without dialog", method: "INFO", toTag: "t1", want: "SIP/2.0 481 Call/Transaction Does Not Exist", stray: 1},
		{name: "update without dialog", method: "UPDATE", toTag: "t1", want: "SIP/2.0 481 Call/Transaction Does Not Exist", stray: 1},
		{name: "re-invite without dialog", method: "INVITE", toTag: "t1", want: "SIP/2.0 481 Call/Transaction Does Not Exist", stray: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, invites := startUDP(t)
			assert.Equal(t, tc.want, exchange(t, s, tc.method, tc.toTag, ""))
			assert.Equal(t, tc.stray, s.Stats().Stray)
			assert.Zero(t, invites.Load())
			assert.Zero(t, s.Stats().Invites, "in-dialog requests are not counted as new calls")
		})
	}
}
