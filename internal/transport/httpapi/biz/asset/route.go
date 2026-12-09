package asset

import "github.com/go-chi/chi/v5"

// Route mounts the asset endpoints.
func Route(r chi.Router, h *Handler) {
	r.Route("/assets", func(r chi.Router) {
		r.Get("/", h.list)
		r.Post("/", h.put)
		r.Delete("/{id}", h.delete)
	})
}
