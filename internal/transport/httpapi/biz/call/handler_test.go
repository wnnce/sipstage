package call

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

func newRouter(t *testing.T, owner string) (http.Handler, *store.History) {
	t.Helper()
	history := store.NewHistory(time.Hour)
	h := NewHandler(base.New(slog.New(slog.DiscardHandler)), history)
	return apitest.Router(owner, func(r chi.Router) { Route(r, h) }), history
}

func TestCallsAndEvents(t *testing.T) {
	router, history := newRouter(t, "probe")
	history.Observe("probe", "s_1", &sipstage.CallIncoming{
		EventHeader: sipstage.EventHeader{CallID: "c_1"},
		CallInfo:    sipstage.CallInfo{ID: "c_1", Number: "9001"},
	})
	history.Observe("other", "s_2", &sipstage.CallIncoming{
		EventHeader: sipstage.EventHeader{CallID: "c_2"},
		CallInfo:    sipstage.CallInfo{ID: "c_2", Number: "9002"},
	})

	status, body := apitest.Do(t, router, http.MethodGet, "/calls/", nil)
	require.Equal(t, http.StatusOK, status)
	calls := apitest.Decode[api.CallList](t, body).Calls
	require.Len(t, calls, 1, "only the owner's calls")
	assert.Equal(t, "9001", calls[0].Info.Number)

	status, body = apitest.Do(t, router, http.MethodGet, "/calls/c_1/events", nil)
	require.Equal(t, http.StatusOK, status)
	events := apitest.Decode[api.EventList](t, body).Events
	require.Len(t, events, 1)
	assert.Contains(t, string(events[0]), `"type":"call.incoming"`)

	status, body = apitest.Do(t, router, http.MethodGet, "/calls/c_2", nil)
	assert.Equal(t, http.StatusNotFound, status, "another owner's call")
	assert.Equal(t, "not_found", apitest.Decode[api.Error](t, body).Code)

	status, _ = apitest.Do(t, router, http.MethodGet, "/calls/?limit=many", nil)
	assert.Equal(t, http.StatusBadRequest, status)
}
