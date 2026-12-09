// Package asset serves uploaded audio for media.play.
package asset

import (
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/pkg/api"
)

// Store manages uploaded audio.
type Store interface {
	Put(owner, name string, wav io.Reader) (store.AssetInfo, error)
	List(owner string) []store.AssetInfo
	Delete(owner, id string) error
}

// Handler serves /v1/assets.
type Handler struct {
	*base.Handler
	assets Store
}

// NewHandler returns the asset handler.
func NewHandler(b *base.Handler, assets Store) *Handler {
	return &Handler{Handler: b, assets: assets}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	infos := h.assets.List(h.Owner(r))
	out := api.AssetList{Assets: make([]api.Asset, 0, len(infos))}
	for _, a := range infos {
		out.Assets = append(out.Assets, toAPI(a))
	}
	h.OK(w, out)
}

// put stores the request body, a mono WAV, under ?name=.
func (h *Handler) put(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, store.MaxAssetBytes)
	info, err := h.assets.Put(h.Owner(r), r.URL.Query().Get("name"), body)
	if err != nil {
		h.Error(w, r, err)
		return
	}
	h.Created(w, toAPI(info))
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.assets.Delete(h.Owner(r), chi.URLParam(r, "id")); err != nil {
		h.Error(w, r, err)
		return
	}
	h.NoContent(w)
}

func toAPI(a store.AssetInfo) api.Asset {
	return api.Asset{ID: a.ID, Name: a.Name, Duration: a.Duration, CreatedAt: a.CreatedAt}
}
