package recording

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

type fakeRecordings struct{}

func (fakeRecordings) Get(string, string) (store.RecordingInfo, string, error) {
	return store.RecordingInfo{}, "", sipstage.ErrNotFound
}

func (fakeRecordings) Retain(_, id string, d time.Duration) (store.RecordingInfo, error) {
	return store.RecordingInfo{ID: id, ExpiresAt: time.Unix(0, 0).Add(d).UTC()}, nil
}

func TestRetain(t *testing.T) {
	h := NewHandler(base.New(slog.New(slog.DiscardHandler)), fakeRecordings{})
	router := apitest.Router("probe", func(r chi.Router) { Route(r, h) })

	for _, bad := range []string{`{"retention":"forever"}`, `{"retention":"-1h"}`, `{"keep":"1h"}`, `not json`} {
		status, _ := apitest.Do(t, router, http.MethodPost, "/recordings/r_1/retain", strings.NewReader(bad))
		assert.Equal(t, http.StatusBadRequest, status, bad)
	}
	status, body := apitest.Do(t, router, http.MethodPost, "/recordings/r_1/retain", strings.NewReader(`{"retention":"48h"}`))
	assert.Equal(t, http.StatusOK, status)
	rec := apitest.Decode[api.Recording](t, body)
	assert.Equal(t, "r_1", rec.ID)
	assert.Equal(t, time.Unix(0, 0).Add(48*time.Hour).UTC(), rec.ExpiresAt)

	status, _ = apitest.Do(t, router, http.MethodGet, "/recordings/r_missing", nil)
	assert.Equal(t, http.StatusNotFound, status)
}
