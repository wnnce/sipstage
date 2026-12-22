// Package client implements sipstage.Platform against a remote sipd over
// its WebSocket protocol and wraps the consumer REST and admin HTTP APIs.
// Business programs use it just like pkg/sipstage/local.
package client

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lxzan/gws"

	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Client connects to a sipd API endpoint for both WebSocket sessions and
// REST calls.
type Client struct {
	url       string // WebSocket endpoint, e.g. "ws://host:8080/v1/ws"
	httpBase  string // HTTP origin (+ optional prefix), e.g. "http://host:8080"
	token     string
	log       *slog.Logger
	reconnect bool
	proto     protocol.Factory
	http      *http.Client
}

var _ sipstage.Platform = (*Client)(nil)

// Option configures a Client.
type Option func(*Client)

// WithLogger sets the logger. The default discards logs.
func WithLogger(log *slog.Logger) Option { return func(c *Client) { c.log = log } }

// WithReconnect turns automatic resumption on (the default) or off. With it,
// a session opened with a DetachTimeout outlives a dropped connection: the
// client reconnects and resumes it within the timeout, and its events go on
// without a gap. Without it, the session ends with its connection and
// Resume is up to the caller.
func WithReconnect(enabled bool) Option { return func(c *Client) { c.reconnect = enabled } }

// WithProtocol selects the wire codec factory used for WebSocket connections
// (defaults to protocol.NewBinaryV1).
func WithProtocol(f protocol.Factory) Option {
	return func(c *Client) {
		if f != nil {
			c.proto = f
		}
	}
}

// WithHTTPClient sets the *http.Client used for REST API requests.
// Defaults to a fresh *http.Client using http.DefaultTransport.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.http = hc
		}
	}
}

// New returns a client for endpoint authenticating with token.
// endpoint may be a WebSocket URL (e.g. "ws://host:8080/v1/ws") or an HTTP
// base URL (e.g. "http://host:8080" or "https://sip.example.com"); both
// WebSocket sessions and REST API calls work on the returned Client.
func New(endpoint, token string, opts ...Option) *Client {
	wsURL, httpBase := resolveEndpoints(endpoint)
	c := &Client{
		url:       wsURL,
		httpBase:  httpBase,
		token:     token,
		log:       slog.New(slog.DiscardHandler),
		reconnect: true,
		proto:     protocol.NewBinaryV1,
		http:      &http.Client{},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// resolveEndpoints derives both the WebSocket URL and HTTP base URL from
// either an http(s):// base URL or a ws(s)://.../v1/ws URL.
func resolveEndpoints(raw string) (wsURL, httpBase string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw, strings.TrimRight(raw, "/")
	}

	httpScheme, wsScheme := u.Scheme, u.Scheme
	switch strings.ToLower(u.Scheme) {
	case "ws":
		httpScheme, wsScheme = "http", "ws"
	case "wss":
		httpScheme, wsScheme = "https", "wss"
	case "http":
		httpScheme, wsScheme = "http", "ws"
	case "https":
		httpScheme, wsScheme = "https", "wss"
	}

	basePath := strings.TrimRight(u.Path, "/")
	if p, ok := strings.CutSuffix(basePath, "/v1/ws"); ok {
		basePath = p
	} else if p, ok := strings.CutSuffix(basePath, "/v1"); ok {
		basePath = p
	}

	hu := *u
	hu.Scheme = httpScheme
	hu.Path = basePath
	hu.RawPath = ""
	hu.RawQuery = ""
	hu.Fragment = ""

	wu := *u
	wu.Scheme = wsScheme
	wu.Path = basePath + "/v1/ws"
	wu.RawPath = ""

	return wu.String(), strings.TrimRight(hu.String(), "/")
}

// Open implements sipstage.Platform.
func (c *Client) Open(ctx context.Context, opts sipstage.SessionOptions) (sipstage.Session, error) {
	return c.start(ctx, &protocol.OpenSessionCmd{Options: opts})
}

// Resume reattaches to a session that was detached by a dropped connection.
// Events after afterSeq are replayed.
func (c *Client) Resume(ctx context.Context, sessionID string, afterSeq uint64) (sipstage.Session, error) {
	return c.start(ctx, &protocol.ResumeSessionCmd{SessionID: sessionID, AfterSeq: afterSeq})
}

func (c *Client) start(ctx context.Context, cmd protocol.Command) (*session, error) {
	s := newSession(c)
	conn, err := c.dial(s)
	if err != nil {
		return nil, err
	}
	s.conn.Store(conn)
	go conn.ReadLoop()

	ack, err := s.do(ctx, cmd)
	if err != nil {
		s.abandon(conn)
		s.end(err)
		return nil, err
	}
	var info protocol.SessionInfo
	if err := ack.DecodeResult(&info); err != nil {
		s.abandon(conn)
		s.end(err)
		return nil, fmt.Errorf("client: decode session info: %w", err)
	}
	s.id = info.SessionID
	s.detach = info.Options.DetachTimeout
	if info.MediaCallID != "" {
		s.adoptMediaCall(info.MediaCallID, stateAnswered)
	}
	c.log.InfoContext(ctx, "session attached", "session_id", s.id, "command", cmd.CommandName(), "protocol", s.codec.Subprotocol())
	return s, nil
}

// dial opens a WebSocket whose events go to s.
func (c *Client) dial(s *session) (*gws.Conn, error) {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.token)
	header.Set("Sec-WebSocket-Protocol", s.codec.Subprotocol())
	conn, resp, err := gws.NewClient(s, &gws.ClientOption{
		Addr:             c.url,
		RequestHeader:    header,
		HandshakeTimeout: 10 * time.Second,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("client: %w", sipstage.ErrUnauthorized)
		}
		return nil, fmt.Errorf("client: connect %s: %w", c.url, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	return conn, nil
}
