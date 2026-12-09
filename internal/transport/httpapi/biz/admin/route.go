package admin

import "github.com/go-chi/chi/v5"

// Route mounts the admin endpoints.
func Route(r chi.Router, h *Handler) {
	r.Get("/healthz", h.healthz)
	r.Get("/readyz", h.readyz)
	r.Get("/version", h.version)
	r.Get("/metrics", h.metrics)
}
