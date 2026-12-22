package client_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/client"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// recordedRequest is a snapshot of one HTTP request received by mockServer.
type recordedRequest struct {
	Method  string
	Path    string
	RawPath string
	Query   url.Values
	Header  http.Header
	Body    []byte
}

type mockRecording struct {
	info api.Recording
	wav  []byte
}

// mockServer is a reusable, stateful httptest-backed stub of sipd's REST and
// admin HTTP contract. It records every request, enforces Bearer auth and an
// optional URL path prefix, serves realistic default responses from in-memory
// state, and supports per-route overrides via on().
type mockServer struct {
	t      *testing.T
	srv    *httptest.Server
	token  string
	prefix string

	mu          sync.Mutex
	requests    []recordedRequest
	overrides   *http.ServeMux
	defaultMux  *http.ServeMux
	hasOverride bool

	numbers    []api.Number
	calls      map[string]api.Call
	callOrder  []string
	callEvents map[string][]json.RawMessage
	assets     map[string]api.Asset
	assetSeq   int
	recordings map[string]mockRecording

	health    api.Status
	ready     api.Status
	readyCode int
	version   api.Version
	metrics   string
}

type mockOption func(*mockServer)

func withMockToken(tok string) mockOption { return func(m *mockServer) { m.token = tok } }
func withMockPrefix(pfx string) mockOption {
	return func(m *mockServer) { m.prefix = strings.TrimRight(pfx, "/") }
}

func newMockServer(t *testing.T, opts ...mockOption) *mockServer {
	t.Helper()
	m := &mockServer{
		t:          t,
		token:      token,
		overrides:  http.NewServeMux(),
		defaultMux: http.NewServeMux(),
		calls:      make(map[string]api.Call),
		callEvents: make(map[string][]json.RawMessage),
		assets:     make(map[string]api.Asset),
		recordings: make(map[string]mockRecording),
		health:     api.Status{Status: api.StatusOK},
		ready:      api.Status{Status: api.StatusReady},
		readyCode:  http.StatusOK,
		version:    api.Version{Version: "v0.0.1-test", Commit: "deadbeef", GoVersion: "go1.27"},
		metrics:    "sipstage_sessions_active{region=\"mock\"} 0\n",
	}
	for _, o := range opts {
		o(m)
	}
	m.registerDefaults()

	handler := http.HandlerFunc(m.serve)
	var root http.Handler = handler
	if m.prefix != "" {
		root = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, m.prefix+"/") && r.URL.Path != m.prefix {
				writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "prefix mismatch")
				return
			}
			http.StripPrefix(m.prefix, handler).ServeHTTP(w, r)
		})
	}
	m.srv = httptest.NewServer(root)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockServer) url() string { return m.srv.URL + m.prefix }

func (m *mockServer) client(opts ...client.Option) *client.Client {
	all := append([]client.Option{client.WithHTTPClient(m.srv.Client())}, opts...)
	return client.New(m.url(), m.token, all...)
}

func (m *mockServer) admin() *client.AdminClient {
	return client.NewAdmin(m.url(), m.srv.Client())
}

// on overrides a single Go 1.22+ ServeMux pattern (e.g. "GET /v1/calls/{id}",
// "GET /readyz") for fault or edge-case injection.
func (m *mockServer) on(pattern string, fn http.HandlerFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.overrides.HandleFunc(pattern, fn)
	m.hasOverride = true
}

func (m *mockServer) seedCall(c api.Call, events ...sipstage.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.calls[c.ID]; !exists {
		m.callOrder = append(m.callOrder, c.ID)
	}
	m.calls[c.ID] = c
	raws := make([]json.RawMessage, 0, len(events))
	for _, ev := range events {
		raw, err := protocol.MarshalEventJSON(ev)
		require.NoError(m.t, err)
		raws = append(raws, raw)
	}
	m.callEvents[c.ID] = raws
}

func (m *mockServer) seedRecording(info api.Recording, wav []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordings[info.ID] = mockRecording{info: info, wav: append([]byte(nil), wav...)}
}

func (m *mockServer) allRequests() []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedRequest(nil), m.requests...)
}

func (m *mockServer) lastRequest() recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	require.NotEmpty(m.t, m.requests, "expected at least one HTTP request")
	return m.requests[len(m.requests)-1]
}

func (m *mockServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))

	rec := recordedRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		RawPath: r.URL.EscapedPath(),
		Query:   r.URL.Query(),
		Header:  r.Header.Clone(),
		Body:    body,
	}
	m.mu.Lock()
	m.requests = append(m.requests, rec)
	hasOverride := m.hasOverride
	m.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/v1/") && m.token != "" {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			writeAPIError(w, http.StatusUnauthorized, sipstage.ErrUnauthorized.Code, "invalid bearer token")
			return
		}
	}

	if hasOverride {
		if h, pattern := m.overrides.Handler(r); pattern != "" {
			h.ServeHTTP(w, r)
			return
		}
	}
	m.defaultMux.ServeHTTP(w, r)
}

func (m *mockServer) registerDefaults() {
	m.defaultMux.HandleFunc("GET /v1/numbers", m.handleListNumbers)
	m.defaultMux.HandleFunc("GET /v1/calls", m.handleListCalls)
	m.defaultMux.HandleFunc("GET /v1/calls/{id}", m.handleGetCall)
	m.defaultMux.HandleFunc("GET /v1/calls/{id}/events", m.handleCallEvents)
	m.defaultMux.HandleFunc("POST /v1/assets", m.handleUploadAsset)
	m.defaultMux.HandleFunc("GET /v1/assets", m.handleListAssets)
	m.defaultMux.HandleFunc("DELETE /v1/assets/{id}", m.handleDeleteAsset)
	m.defaultMux.HandleFunc("GET /v1/recordings/{id}", m.handleDownloadRecording)
	m.defaultMux.HandleFunc("POST /v1/recordings/{id}/retain", m.handleRetainRecording)

	m.defaultMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		st := m.health
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, st)
	})
	m.defaultMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		st, code := m.ready, m.readyCode
		m.mu.Unlock()
		writeJSON(w, code, st)
	})
	m.defaultMux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		v := m.version
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, v)
	})
	m.defaultMux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		body := m.metrics
		m.mu.Unlock()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = io.WriteString(w, body)
	})
}

func (m *mockServer) handleListNumbers(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	nums := append([]api.Number(nil), m.numbers...)
	m.mu.Unlock()
	if nums == nil {
		nums = []api.Number{}
	}
	writeJSON(w, http.StatusOK, api.NumberList{Numbers: nums})
}

func (m *mockServer) handleListCalls(w http.ResponseWriter, r *http.Request) {
	number := r.URL.Query().Get("number")
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeAPIError(w, http.StatusBadRequest, sipstage.ErrInvalidArgument.Code, "invalid limit")
			return
		}
		limit = n
	}
	m.mu.Lock()
	out := make([]api.Call, 0, len(m.callOrder))
	for _, id := range m.callOrder {
		c := m.calls[id]
		if number != "" && c.Info.Number != number {
			continue
		}
		out = append(out, c)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, api.CallList{Calls: out})
}

func (m *mockServer) handleGetCall(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	c, ok := m.calls[id]
	m.mu.Unlock()
	if !ok {
		writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "call not found")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (m *mockServer) handleCallEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	evs, ok := m.callEvents[id]
	m.mu.Unlock()
	if !ok {
		writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "call not found")
		return
	}
	writeJSON(w, http.StatusOK, api.EventList{Events: evs})
}

func (m *mockServer) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if len(raw) == 0 {
		writeAPIError(w, http.StatusBadRequest, sipstage.ErrInvalidArgument.Code, "empty wav")
		return
	}
	m.mu.Lock()
	m.assetSeq++
	a := api.Asset{
		ID:        fmt.Sprintf("a_mock_%d", m.assetSeq),
		Name:      r.URL.Query().Get("name"),
		Duration:  200 * time.Millisecond,
		CreatedAt: time.Now().UTC(),
	}
	m.assets[a.ID] = a
	m.mu.Unlock()
	writeJSON(w, http.StatusCreated, a)
}

func (m *mockServer) handleListAssets(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	out := make([]api.Asset, 0, len(m.assets))
	for _, a := range m.assets {
		out = append(out, a)
	}
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, api.AssetList{Assets: out})
}

func (m *mockServer) handleDeleteAsset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	_, ok := m.assets[id]
	if ok {
		delete(m.assets, id)
	}
	m.mu.Unlock()
	if !ok {
		writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "asset not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockServer) handleDownloadRecording(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	rec, ok := m.recordings[id]
	m.mu.Unlock()
	if !ok {
		writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "recording not found")
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = w.Write(rec.wav)
}

func (m *mockServer) handleRetainRecording(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body api.RetainRecording
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, sipstage.ErrInvalidArgument.Code, "bad json")
		return
	}
	d, err := time.ParseDuration(body.Retention)
	if err != nil || d <= 0 {
		writeAPIError(w, http.StatusBadRequest, sipstage.ErrInvalidArgument.Code, "invalid retention")
		return
	}
	m.mu.Lock()
	rec, ok := m.recordings[id]
	if ok {
		rec.info.ExpiresAt = time.Now().UTC().Add(d)
		m.recordings[id] = rec
	}
	m.mu.Unlock()
	if !ok {
		writeAPIError(w, http.StatusNotFound, sipstage.ErrNotFound.Code, "recording not found")
		return
	}
	writeJSON(w, http.StatusOK, rec.info)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.Error{Code: code, Message: msg})
}
