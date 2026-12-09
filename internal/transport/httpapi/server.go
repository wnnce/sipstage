package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Server is an HTTP listener with a synchronous Start (so bind errors surface
// at startup) and a graceful Shutdown.
type Server struct {
	name string
	srv  *http.Server
	log  *slog.Logger
	addr net.Addr
}

// NewServer returns a server for handler on addr. WriteTimeout is left unset
// because WebSocket connections are long-lived.
func NewServer(name, addr string, handler http.Handler, log *slog.Logger) *Server {
	return &Server{
		name: name,
		log:  log,
		srv: &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
	}
}

// Start binds the listener and serves in the background.
func (s *Server) Start(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	s.addr = ln.Addr()
	s.log.InfoContext(ctx, "http listening", "server", s.name, "addr", ln.Addr().String())
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.ErrorContext(ctx, "http server stopped", "server", s.name, "err", err)
		}
	}()
	return nil
}

// Addr returns the bound address, valid after Start.
func (s *Server) Addr() net.Addr { return s.addr }

// Shutdown stops accepting requests and waits for in-flight ones until ctx
// is done, then closes whatever is left.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "http shutdown timed out, closing connections", "server", s.name, "err", err)
		return errors.Join(err, s.srv.Close())
	}
	return nil
}
