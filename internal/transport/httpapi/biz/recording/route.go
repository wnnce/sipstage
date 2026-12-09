package recording

import "github.com/go-chi/chi/v5"

// Route mounts the recording endpoints.
func Route(r chi.Router, h *Handler) {
	r.Route("/recordings", func(r chi.Router) {
		r.Get("/{id}", h.get)
		r.Post("/{id}/retain", h.retain)
	})
}
