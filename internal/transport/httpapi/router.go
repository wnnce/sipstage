// Package httpapi serves the REST API and the admin endpoints with chi.
//
// Layout: base holds the shared BaseHandler (principal, decoding, rendering,
// the one error-to-status mapping); middleware holds auth and request
// logging; biz/<domain> holds one handler.go and one route.go per business
// domain; the bodies are pkg/api types. This file only composes the routes.
package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/admin"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/asset"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/call"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/number"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/recording"
	"github.com/wnnce/sipstage/internal/transport/httpapi/middleware"
)

// API are the handlers served under /v1, all behind Auth.
type API struct {
	Auth       *middleware.Authenticator
	WebSocket  http.Handler
	Numbers    *number.Handler
	Calls      *call.Handler
	Assets     *asset.Handler
	Recordings *recording.Handler
}

// NewAPIRouter returns the consumer-facing routes.
func NewAPIRouter(api API, log *slog.Logger) http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.RequestID, middleware.RequestLogger(log), chimw.Recoverer)
	r.Route("/v1", func(r chi.Router) {
		r.Use(api.Auth.Middleware)
		r.Get("/ws", api.WebSocket.ServeHTTP)
		number.Route(r, api.Numbers)
		call.Route(r, api.Calls)
		asset.Route(r, api.Assets)
		recording.Route(r, api.Recordings)
	})
	return r
}

// NewAdminRouter returns the operational routes. Bind them privately.
func NewAdminRouter(h *admin.Handler) http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	admin.Route(r, h)
	return r
}
