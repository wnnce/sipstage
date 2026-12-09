package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/transport/httpapi"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/admin"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/asset"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/call"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/number"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/recording"
	"github.com/wnnce/sipstage/internal/transport/httpapi/middleware"
	"github.com/wnnce/sipstage/internal/transport/ws"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Server is the full sipd process: the platform plus its HTTP listeners.
type Server struct {
	*App
	API   *httpapi.Server
	Admin *httpapi.Server
	WS    *ws.Handler
}

// StartServer starts the platform, the API listener and the admin listener.
func StartServer(ctx context.Context, cfg config.Config, log *slog.Logger) (*Server, error) {
	a, err := Start(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	if len(cfg.API.Tokens) == 0 {
		log.WarnContext(ctx, "no api.tokens configured: every API request will be rejected")
	}
	wsHandler := ws.New(wsPlatform{a.Engine}, base.PrincipalFrom, log)
	b := base.New(log)
	apiRouter := httpapi.NewAPIRouter(httpapi.API{
		Auth:       middleware.NewAuthenticator(principals(cfg.API.Tokens), log),
		WebSocket:  wsHandler,
		Numbers:    number.NewHandler(b, a.Engine),
		Calls:      call.NewHandler(b, a.History),
		Assets:     asset.NewHandler(b, a.Assets),
		Recordings: recording.NewHandler(b, a.Recordings),
	}, log)
	apiServer := httpapi.NewServer("api", cfg.API.Listen, apiRouter, log)

	adminHandler := admin.NewHandler(b, admin.Sources{
		Region:      cfg.Region,
		Ready:       a.SIP.Ready,
		Engine:      a.Engine.Stats,
		SIP:         a.SIP.Stats,
		Connections: wsHandler.Connections,
	})
	adminServer := httpapi.NewServer("admin", cfg.Admin.Listen, httpapi.NewAdminRouter(adminHandler), log)

	if err := adminServer.Start(ctx); err != nil {
		a.Close()
		return nil, err
	}
	if err := apiServer.Start(ctx); err != nil {
		_ = adminServer.Shutdown(context.WithoutCancel(ctx))
		a.Close()
		return nil, err
	}
	return &Server{App: a, API: apiServer, Admin: adminServer, WS: wsHandler}, nil
}

// Shutdown stops accepting HTTP requests, ends every session (sending BYE
// for answered calls) and waits for background work.
func (s *Server) Shutdown(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := s.API.Shutdown(ctx)
	s.Close()
	return errors.Join(err, s.Admin.Shutdown(ctx))
}

func principals(tokens []config.Token) map[string]engine.Principal {
	out := make(map[string]engine.Principal, len(tokens))
	for _, t := range tokens {
		out[t.Token] = engine.Principal{Name: t.Owner, Numbers: t.Numbers, DialTargets: t.DialTargets}
	}
	return out
}

// wsPlatform adapts the engine to the interfaces the WebSocket layer
// defines for itself.
type wsPlatform struct{ eng *engine.Engine }

func (p wsPlatform) Open(ctx context.Context, pr engine.Principal, opts sipstage.SessionOptions) (ws.Session, error) {
	s, err := p.eng.Open(ctx, pr, opts)
	if err != nil {
		return nil, err // not a typed nil
	}
	return s, nil
}

func (p wsPlatform) Session(id string) (ws.Session, bool) {
	s, ok := p.eng.Session(id)
	if !ok {
		return nil, false
	}
	return s, true
}
