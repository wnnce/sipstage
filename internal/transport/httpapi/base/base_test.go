package base

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestStatusByCodeCoversEveryPublicError(t *testing.T) {
	for _, e := range []*sipstage.Error{
		sipstage.ErrInvalidArgument, sipstage.ErrNotFound, sipstage.ErrNumberInUse, sipstage.ErrNumberForbidden, sipstage.ErrDialForbidden,
		sipstage.ErrPoolFull, sipstage.ErrInvalidState, sipstage.ErrMediaBusy, sipstage.ErrCallEnded,
		sipstage.ErrSessionClosed, sipstage.ErrUnauthorized,
	} {
		assert.Contains(t, statusByCode, e.Code)
	}
}

func TestWriteErrorHidesUnexpectedErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil)
	WriteError(rec, req, slog.New(slog.DiscardHandler), errors.New("disk on fire at /var/secret"))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "secret")
	assert.Contains(t, rec.Body.String(), `"code":"internal"`)
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	h := New(slog.New(slog.DiscardHandler))
	var v struct {
		Retention string `json:"retention"`
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/x", strings.NewReader(`{"retension":"1h"}`))
	err := h.Decode(httptest.NewRecorder(), req, &v)
	require.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestQueryInt(t *testing.T) {
	h := New(slog.New(slog.DiscardHandler))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x?limit=5&bad=-1", nil)
	n, err := h.QueryInt(req, "limit", 0)
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	n, err = h.QueryInt(req, "missing", 7)
	require.NoError(t, err)
	assert.Equal(t, 7, n)
	_, err = h.QueryInt(req, "bad", 0)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}
