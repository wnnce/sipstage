package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/logging"
)

// The log level follows the response status; a WebSocket upgrade, which
// writes no status through the wrapper, is logged as 101.
func TestRequestLogger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int // 0: the handler writes nothing
		upgrade bool
		want    int
		level   string
	}{
		{name: "ok", status: http.StatusOK, want: http.StatusOK, level: "INFO"},
		{name: "client error", status: http.StatusNotFound, want: http.StatusNotFound, level: "WARN"},
		{name: "server error", status: http.StatusBadGateway, want: http.StatusBadGateway, level: "ERROR"},
		{name: "websocket upgrade", upgrade: true, want: http.StatusSwitchingProtocols, level: "INFO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&out, nil))
			h := chimw.RequestID(RequestLogger(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.NotEmpty(t, logging.Attrs(r.Context()), "the request ID reaches the handler's context")
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
			})))
			var header []string
			if tc.upgrade {
				header = []string{"Upgrade", "websocket"}
			}
			apitest.Do(t, h, http.MethodGet, "/v1/numbers", nil, header...)

			var rec map[string]any
			require.NoError(t, json.Unmarshal(out.Bytes(), &rec), out.String())
			assert.Equal(t, tc.level, rec["level"])
			assert.InDelta(t, tc.want, rec["status"], 0)
			assert.Equal(t, "/v1/numbers", rec["path"])
		})
	}
}
