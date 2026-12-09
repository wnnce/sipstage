package middleware

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
)

func TestAuthenticator(t *testing.T) {
	auth := NewAuthenticator(map[string]engine.Principal{"good-token": {Name: "probe"}}, slog.New(slog.DiscardHandler))
	h := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := base.PrincipalFrom(r)
		_, _ = w.Write([]byte(p.Name))
	}))

	for name, header := range map[string][]string{
		"no header":        nil,
		"unknown token":    {"Authorization", "Bearer bad-token"},
		"no bearer scheme": {"Authorization", "good-token"},
		"lowercase scheme": {"Authorization", "bearer good-token"},
		"empty token":      {"Authorization", "Bearer "},
		"token prefix":     {"Authorization", "Bearer good"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := apitest.Do(t, h, http.MethodGet, "/", nil, header...)
			assert.Equal(t, http.StatusUnauthorized, status)
			assert.Equal(t, "unauthorized", apitest.Decode[api.Error](t, body).Code)
		})
	}
	status, body := apitest.Do(t, h, http.MethodGet, "/", nil, "Authorization", "Bearer good-token")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "probe", string(body), "the principal reaches the handler")
}
