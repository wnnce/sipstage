package httpapi

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/asset"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/call"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/number"
	"github.com/wnnce/sipstage/internal/transport/httpapi/biz/recording"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/internal/transport/httpapi/middleware"
)

type noNumbers struct{}

func (noNumbers) Reservations(string) []engine.NumberInfo { return nil }

// Every /v1 route, the WebSocket included, sits behind authentication.
func TestAPIRoutesRequireAuth(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	assets, err := store.OpenAssets(t.TempDir())
	require.NoError(t, err)
	recordings, err := store.OpenRecordings(t.TempDir(), log)
	require.NoError(t, err)
	b := base.New(log)
	router := NewAPIRouter(API{
		Auth:       middleware.NewAuthenticator(map[string]engine.Principal{"good-token": {Name: "probe"}}, log),
		WebSocket:  http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		Numbers:    number.NewHandler(b, noNumbers{}),
		Calls:      call.NewHandler(b, store.NewHistory(time.Hour)),
		Assets:     asset.NewHandler(b, assets),
		Recordings: recording.NewHandler(b, recordings),
	}, log)

	for _, path := range []string{"/v1/ws", "/v1/numbers", "/v1/calls", "/v1/assets", "/v1/recordings/r_1"} {
		status, _ := apitest.Do(t, router, http.MethodGet, path, nil)
		assert.Equal(t, http.StatusUnauthorized, status, path)
	}
	status, _ := apitest.Do(t, router, http.MethodGet, "/v1/ws", nil, "Authorization", "Bearer good-token")
	assert.Equal(t, http.StatusTeapot, status)
	status, _ = apitest.Do(t, router, http.MethodGet, "/v1/numbers", nil, "Authorization", "Bearer good-token")
	assert.Equal(t, http.StatusOK, status)
}
