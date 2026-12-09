// Package number serves the caller's number reservations.
package number

import (
	"net/http"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/pkg/api"
)

// Reservations lists live reservations by owner.
type Reservations interface {
	Reservations(owner string) []engine.NumberInfo
}

// Handler serves /v1/numbers.
type Handler struct {
	*base.Handler
	numbers Reservations
}

// NewHandler returns the number handler.
func NewHandler(b *base.Handler, numbers Reservations) *Handler {
	return &Handler{Handler: b, numbers: numbers}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	infos := h.numbers.Reservations(h.Owner(r))
	out := api.NumberList{Numbers: make([]api.Number, 0, len(infos))}
	for _, n := range infos {
		out.Numbers = append(out.Numbers, api.Number{
			Number:    n.Number,
			SessionID: n.SessionID,
			ExpiresAt: n.ExpiresAt,
			MaxCalls:  n.MaxCalls,
			Labels:    n.Labels,
		})
	}
	h.OK(w, out)
}
