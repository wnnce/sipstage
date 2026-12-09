package call

import "github.com/go-chi/chi/v5"

// Route mounts the call endpoints.
func Route(r chi.Router, h *Handler) {
	r.Route("/calls", func(r chi.Router) {
		r.Get("/", h.list)
		r.Get("/{id}", h.get)
		r.Get("/{id}/events", h.events)
	})
}
