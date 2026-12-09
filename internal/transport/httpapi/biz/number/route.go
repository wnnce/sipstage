package number

import "github.com/go-chi/chi/v5"

// Route mounts the number endpoints.
func Route(r chi.Router, h *Handler) {
	r.Get("/numbers", h.list)
}
