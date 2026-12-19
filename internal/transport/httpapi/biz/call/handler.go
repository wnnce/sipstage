// Package call serves call history and per-call event logs.
package call

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/wnnce/sipstage/internal/store"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// History looks up past and current calls.
type History interface {
	List(store.CallFilter) []store.CallRecord
	Get(owner, id string) (store.CallRecord, []sipstage.Event, bool)
}

// Handler serves /v1/calls.
type Handler struct {
	*base.Handler
	history History
}

// NewHandler returns the call handler.
func NewHandler(b *base.Handler, history History) *Handler {
	return &Handler{Handler: b, history: history}
}

// list returns the caller's calls, newest first: ?number= filters, ?limit= bounds.
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	limit, err := h.QueryInt(r, "limit", 0)
	if err != nil {
		h.Error(w, r, err)
		return
	}
	records := h.history.List(store.CallFilter{Owner: h.Owner(r), Number: r.URL.Query().Get("number"), Limit: limit})
	out := api.CallList{Calls: make([]api.Call, 0, len(records))}
	for _, rec := range records {
		out.Calls = append(out.Calls, toAPI(rec))
	}
	h.OK(w, out)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	rec, _, ok := h.history.Get(h.Owner(r), chi.URLParam(r, "id"))
	if !ok {
		h.Error(w, r, sipstage.ErrNotFound)
		return
	}
	h.OK(w, toAPI(rec))
}

// events returns the full event log of a call in the WebSocket JSON form.
func (h *Handler) events(w http.ResponseWriter, r *http.Request) {
	_, events, ok := h.history.Get(h.Owner(r), chi.URLParam(r, "id"))
	if !ok {
		h.Error(w, r, sipstage.ErrNotFound)
		return
	}
	out := api.EventList{Events: make([]json.RawMessage, 0, len(events))}
	for _, e := range events {
		raw, err := protocol.MarshalEventJSON(e)
		if err != nil {
			h.Error(w, r, err)
			return
		}
		out.Events = append(out.Events, raw)
	}
	h.OK(w, out)
}

func toAPI(rec store.CallRecord) api.Call {
	return api.Call{
		ID:            rec.ID,
		SessionID:     rec.SessionID,
		Info:          rec.Info,
		StartedAt:     rec.StartedAt,
		AnsweredAt:    rec.AnsweredAt,
		EndedAt:       rec.EndedAt,
		Codec:         rec.Codec,
		Cause:         rec.Cause,
		Code:          rec.Code,
		Duration:      rec.Duration,
		Stats:         rec.Stats,
		EventsDropped: rec.EventsDropped,
	}
}
