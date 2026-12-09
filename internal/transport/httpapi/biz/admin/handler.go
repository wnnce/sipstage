// Package admin serves the operational endpoints: health, readiness,
// version and Prometheus metrics. Bind them privately.
package admin

import (
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/sip"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/version"
	"github.com/wnnce/sipstage/pkg/api"
)

// Sources are the components the admin endpoints report on.
type Sources struct {
	Region      string
	Ready       func() bool
	Engine      func() engine.Stats
	SIP         func() sip.Stats
	Connections func() int64
}

// Handler serves the admin endpoints.
type Handler struct {
	*base.Handler
	src Sources
}

// NewHandler returns the admin handler.
func NewHandler(b *base.Handler, src Sources) *Handler {
	return &Handler{Handler: b, src: src}
}

func (h *Handler) healthz(w http.ResponseWriter, _ *http.Request) {
	h.OK(w, api.Status{Status: api.StatusOK})
}

// readyz turns ready once SIP is listening.
func (h *Handler) readyz(w http.ResponseWriter, _ *http.Request) {
	if !h.src.Ready() {
		base.WriteJSON(w, http.StatusServiceUnavailable, api.Status{Status: api.StatusStarting})
		return
	}
	h.OK(w, api.Status{Status: api.StatusReady})
}

func (h *Handler) version(w http.ResponseWriter, _ *http.Request) {
	v := version.Get()
	h.OK(w, api.Version{Version: v.Version, Commit: v.Commit, BuildTime: v.BuildTime, GoVersion: v.GoVersion})
}

// metrics writes the Prometheus text exposition format. The set is small
// enough that a client library is not worth the dependency.
func (h *Handler) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	e, s := h.src.Engine(), h.src.SIP()
	m := metricWriter{w: w, region: h.src.Region}
	m.gauge("sipstage_sessions_active", "Open sessions.", float64(e.SessionsActive))
	m.gauge("sipstage_numbers_active", "Live number reservations.", float64(e.NumbersActive))
	m.gauge("sipstage_calls_active", "Calls in progress.", float64(e.CallsActive))
	m.gauge("sipstage_ws_connections_active", "Open WebSocket connections.", float64(h.src.Connections()))
	m.counter("sipstage_calls_total", "Calls routed to a session.", float64(e.CallsTotal))
	m.counter("sipstage_unexpected_calls_total", "INVITEs to numbers nobody reserved.", float64(e.UnexpectedCalls))
	m.counter("sipstage_observer_dropped_total", "Events the history never got because its backlog was full.", float64(e.ObserverDropped))
	m.counter("sipstage_sip_invites_total", "INVITEs received from allowed sources.", float64(s.Invites))
	m.counter("sipstage_sip_dropped_total", "SIP requests dropped because of their source.", float64(s.Dropped))
	m.counter("sipstage_sip_stray_total", "In-dialog requests that matched no dialog.", float64(s.Stray))

	m.header("sipstage_calls_ended_total", "Ended calls by cause.", "counter")
	for _, cause := range slices.Sorted(maps.Keys(e.CallsEnded)) {
		m.sample("sipstage_calls_ended_total", fmt.Sprintf(`,cause=%q`, cause), float64(e.CallsEnded[cause]))
	}
}
