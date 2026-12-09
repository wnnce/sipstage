package admin

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/sip"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
)

func TestAdminRoutes(t *testing.T) {
	ready := false
	h := NewHandler(base.New(slog.New(slog.DiscardHandler)), Sources{
		Region: "cn-north",
		Ready:  func() bool { return ready },
		Engine: func() engine.Stats {
			return engine.Stats{SessionsActive: 2, CallsEnded: map[string]uint64{"local_hangup": 3}}
		},
		SIP:         func() sip.Stats { return sip.Stats{Dropped: 70263} },
		Connections: func() int64 { return 1 },
	})
	router := chi.NewRouter()
	Route(router, h)

	status, body := apitest.Do(t, router, http.MethodGet, "/healthz", nil)
	assert.Equal(t, http.StatusOK, status, "alive before ready")
	assert.Equal(t, api.StatusOK, apitest.Decode[api.Status](t, body).Status)

	status, body = apitest.Do(t, router, http.MethodGet, "/readyz", nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, api.StatusStarting, apitest.Decode[api.Status](t, body).Status)
	ready = true
	status, _ = apitest.Do(t, router, http.MethodGet, "/readyz", nil)
	assert.Equal(t, http.StatusOK, status)

	status, body = apitest.Do(t, router, http.MethodGet, "/version", nil)
	assert.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, apitest.Decode[api.Version](t, body).Version)

	_, body = apitest.Do(t, router, http.MethodGet, "/metrics", nil)
	metrics := string(body)
	assert.Contains(t, metrics, `sipstage_sessions_active{region="cn-north"} 2`)
	assert.Contains(t, metrics, `sipstage_sip_dropped_total{region="cn-north"} 70263`)
	assert.Contains(t, metrics, `sipstage_calls_ended_total{region="cn-north",cause="local_hangup"} 3`)
	assert.Contains(t, metrics, "# TYPE sipstage_calls_total counter")
}
