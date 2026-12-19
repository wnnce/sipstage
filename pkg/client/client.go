// Package client implements sipstage.Platform against a remote sipd over
// its WebSocket protocol. Business programs use it exactly like
// pkg/sipstage/local.
package client

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/lxzan/gws"

	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Client connects to a sipd API endpoint.
type Client struct {
	url       string
	token     string
	log       *slog.Logger
	reconnect bool
	proto     protocol.Factory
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

// New returns a client for url (e.g. "ws://host:8080/v1/ws") authenticating
// with token.
func New(url, token string, opts ...Option) *Client {
	c := &Client{
		url:       url,
		token:     token,
		log:       slog.New(slog.DiscardHandler),
		reconnect: true,
		proto:     protocol.NewBinaryV1,
	}
	for _, o := range opts {
		o(c)
	}
	return c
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
