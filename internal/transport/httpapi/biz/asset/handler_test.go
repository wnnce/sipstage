package asset

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
)

func TestAssetRoundTrip(t *testing.T) {
	assets, err := store.OpenAssets(t.TempDir())
	require.NoError(t, err)
	h := NewHandler(base.New(slog.New(slog.DiscardHandler)), assets)
	router := apitest.Router("probe", func(r chi.Router) { Route(r, h) })

	status, _ := apitest.Do(t, router, http.MethodPost, "/assets/?name=x.wav", strings.NewReader("not a wav"))
	assert.Equal(t, http.StatusBadRequest, status)

	// 44-byte header for an empty mono 8 kHz PCM WAV.
	wav := bytes.NewBufferString("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	status, body := apitest.Do(t, router, http.MethodPost, "/assets/?name=empty.wav", wav)
	require.Equal(t, http.StatusCreated, status)
	created := apitest.Decode[api.Asset](t, body)
	assert.Equal(t, "empty.wav", created.Name)

	status, body = apitest.Do(t, router, http.MethodGet, "/assets/", nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []api.Asset{created}, apitest.Decode[api.AssetList](t, body).Assets)

	status, _ = apitest.Do(t, router, http.MethodDelete, "/assets/"+created.ID, nil)
	assert.Equal(t, http.StatusNoContent, status)
	status, _ = apitest.Do(t, router, http.MethodDelete, "/assets/"+created.ID, nil)
	assert.Equal(t, http.StatusNotFound, status)
}
