// Package base holds what every REST handler shares: the authenticated
// principal, request decoding, and rendering of results and errors. Each
// business handler embeds *Handler.
package base

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// maxBodyBytes bounds JSON request bodies.
const maxBodyBytes = 1 << 20

// Handler is embedded by every business handler.
type Handler struct {
	log *slog.Logger
}

// New returns the shared handler.
func New(log *slog.Logger) *Handler { return &Handler{log: log} }

// Owner returns the name of the authenticated principal.
func (h *Handler) Owner(r *http.Request) string {
	p, _ := PrincipalFrom(r)
	return p.Name
}

// Decode reads a JSON body into v. Unknown fields are rejected so typos in
// requests do not pass silently.
func (h *Handler) Decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("httpapi: decode body: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	return nil
}

// QueryInt reads an optional integer query parameter.
func (h *Handler) QueryInt(r *http.Request, name string, def int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("httpapi: %s=%q must be a non-negative integer: %w", name, raw, sipstage.ErrInvalidArgument)
	}
	return n, nil
}

// OK writes v as a 200 response.
func (h *Handler) OK(w http.ResponseWriter, v any) { WriteJSON(w, http.StatusOK, v) }

// Created writes v as a 201 response.
func (h *Handler) Created(w http.ResponseWriter, v any) { WriteJSON(w, http.StatusCreated, v) }

// NoContent writes an empty 204 response.
func (h *Handler) NoContent(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// Error renders err; see WriteError.
func (h *Handler) Error(w http.ResponseWriter, r *http.Request, err error) {
	WriteError(w, r, h.log, err)
}

// statusByCode maps platform error codes to HTTP statuses. It is the only
// place that does.
var statusByCode = map[string]int{
	sipstage.ErrInvalidArgument.Code: http.StatusBadRequest,
	sipstage.ErrUnauthorized.Code:    http.StatusUnauthorized,
	sipstage.ErrNumberForbidden.Code: http.StatusForbidden,
	sipstage.ErrDialForbidden.Code:   http.StatusForbidden,
	sipstage.ErrNotFound.Code:        http.StatusNotFound,
	sipstage.ErrNumberInUse.Code:     http.StatusConflict,
	sipstage.ErrInvalidState.Code:    http.StatusConflict,
	sipstage.ErrMediaBusy.Code:       http.StatusConflict,
	sipstage.ErrCallEnded.Code:       http.StatusGone,
	sipstage.ErrSessionClosed.Code:   http.StatusGone,
	sipstage.ErrPoolFull.Code:        http.StatusServiceUnavailable,
}

// WriteJSON writes v with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError renders err as api.Error with the status of its code.
// Unexpected errors are logged and reported without detail.
func WriteError(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	code := sipstage.CodeOf(err)
	status, known := statusByCode[code]
	message := err.Error()
	if !known {
		status = http.StatusInternalServerError
		log.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "err", err)
		message = "internal error"
	}
	WriteJSON(w, status, api.Error{Code: code, Message: message})
}

type principalKey struct{}

// WithPrincipal attaches the authenticated principal to ctx.
func WithPrincipal(ctx context.Context, p engine.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal attached by WithPrincipal.
func PrincipalFrom(r *http.Request) (engine.Principal, bool) {
	p, ok := r.Context().Value(principalKey{}).(engine.Principal)
	return p, ok
}
