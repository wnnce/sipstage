// Package recording serves call recordings.
package recording

import (
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Store serves recording files.
type Store interface {
	Get(owner, id string) (store.RecordingInfo, string, error)
	Retain(owner, id string, d time.Duration) (store.RecordingInfo, error)
}

// Handler serves /v1/recordings.
type Handler struct {
	*base.Handler
	recordings Store
}

// NewHandler returns the recording handler.
func NewHandler(b *base.Handler, recordings Store) *Handler {
	return &Handler{Handler: b, recordings: recordings}
}

// get downloads the WAV.
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	info, path, err := h.recordings.Get(h.Owner(r), chi.URLParam(r, "id"))
	if err != nil {
		h.Error(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", info.ID+".wav"))
	http.ServeFile(w, r, path) //nolint:gosec // G703: path comes from the store's metadata, not the request
}

// retain keeps a recording for longer, counted from now.
func (h *Handler) retain(w http.ResponseWriter, r *http.Request) {
	var req api.RetainRecording
	if err := h.Decode(w, r, &req); err != nil {
		h.Error(w, r, err)
		return
	}
	d, err := time.ParseDuration(req.Retention)
	if err != nil || d <= 0 {
		h.Error(w, r, fmt.Errorf("httpapi: retention %q must be a positive duration: %w", req.Retention, sipstage.ErrInvalidArgument))
		return
	}
	info, err := h.recordings.Retain(h.Owner(r), chi.URLParam(r, "id"), d)
	if err != nil {
		h.Error(w, r, err)
		return
	}
	h.OK(w, api.Recording{
		ID:        info.ID,
		CallID:    info.CallID,
		CreatedAt: info.CreatedAt,
		ExpiresAt: info.ExpiresAt,
		Duration:  info.Duration,
		Ready:     info.Ready,
	})
}
