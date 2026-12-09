// Package middleware holds the HTTP middleware of the API: authentication
// and request logging.
package middleware

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Authenticator maps bearer tokens to principals.
type Authenticator struct {
	tokens map[string]engine.Principal
	log    *slog.Logger
}

// NewAuthenticator returns an authenticator for the given tokens.
func NewAuthenticator(tokens map[string]engine.Principal, log *slog.Logger) *Authenticator {
	return &Authenticator{tokens: tokens, log: log}
}

// lookup compares against every token in constant time.
func (a *Authenticator) lookup(token string) (engine.Principal, bool) {
	var found engine.Principal
	ok := false
	for t, p := range a.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			found, ok = p, true
		}
	}
	return found, ok
}

// Middleware rejects requests without a valid "Authorization: Bearer" token
// and attaches the principal to the request context.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, valid := a.lookup(token)
		if !ok || !valid {
			base.WriteError(w, r, a.log, sipstage.ErrUnauthorized)
			return
		}
		ctx := base.WithPrincipal(r.Context(), p)
		ctx = logging.With(ctx, "owner", p.Name)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
