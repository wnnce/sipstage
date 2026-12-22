package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/client"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestMockRESTContractAndPrefix(t *testing.T) {
	m := newMockServer(t, withMockPrefix("/gw"))
	m.numbers = []api.Number{{Number: "9000000001", SessionID: "s_1", MaxCalls: 2}}
	m.seedCall(
		api.Call{
			ID:        "c_1",
			SessionID: "s_1",
			Info:      sipstage.CallInfo{ID: "c_1", Number: "9000000001", Direction: sipstage.DirectionInbound},
			Cause:     sipstage.CauseRemoteHangup,
			Duration:  3 * time.Second,
		},
		&sipstage.CallIncoming{
			EventHeader: sipstage.EventHeader{Seq: 1, At: 10 * time.Millisecond, CallID: "c_1"},
			CallInfo:    sipstage.CallInfo{ID: "c_1", Number: "9000000001"},
		},
		&sipstage.CallEnded{
			EventHeader: sipstage.EventHeader{Seq: 2, At: 3 * time.Second, CallID: "c_1"},
			Cause:       sipstage.CauseRemoteHangup,
		},
	)
	m.seedCall(api.Call{
		ID:        "c_2",
		SessionID: "s_1",
		Info:      sipstage.CallInfo{ID: "c_2", Number: "9000000002", Direction: sipstage.DirectionOutbound},
	})
	m.seedRecording(api.Recording{ID: "rec_1", CallID: "c_1", Ready: true, Duration: 3 * time.Second}, []byte("RIFFmockwav"))

	c := m.client()

	// GET /gw/v1/numbers
	nums, err := c.ListNumbers(t.Context())
	require.NoError(t, err)
	require.Len(t, nums, 1)
	assert.Equal(t, "9000000001", nums[0].Number)
	req := m.lastRequest()
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "/v1/numbers", req.Path)
	assert.Equal(t, "Bearer "+token, req.Header.Get("Authorization"))

	// GET /gw/v1/calls?number=...&limit=...
	calls, err := c.ListCalls(t.Context(), client.ListCallsOptions{Number: "9000000001", Limit: 5})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Equal(t, "c_1", calls[0].ID)
	req = m.lastRequest()
	assert.Equal(t, "9000000001", req.Query.Get("number"))
	assert.Equal(t, "5", req.Query.Get("limit"))

	// GET /gw/v1/calls/{id}
	got, err := c.GetCall(t.Context(), "c_1")
	require.NoError(t, err)
	assert.Equal(t, 3*time.Second, got.Duration)

	// GET /gw/v1/calls/{id}/events
	evs, err := c.CallEvents(t.Context(), "c_1")
	require.NoError(t, err)
	require.Len(t, evs, 2)
	assert.IsType(t, &sipstage.CallIncoming{}, evs[0])
	assert.IsType(t, &sipstage.CallEnded{}, evs[1])

	// POST /gw/v1/assets?name=...
	asset, err := c.UploadAsset(t.Context(), "hello world&1.wav", bytes.NewReader([]byte("WAVDATA")))
	require.NoError(t, err)
	assert.Equal(t, "hello world&1.wav", asset.Name)
	req = m.lastRequest()
	assert.Equal(t, "audio/wav", req.Header.Get("Content-Type"))
	assert.Equal(t, "hello world&1.wav", req.Query.Get("name"))
	assert.Equal(t, []byte("WAVDATA"), req.Body)

	// GET /gw/v1/assets & DELETE /gw/v1/assets/{id}
	assets, err := c.ListAssets(t.Context())
	require.NoError(t, err)
	require.Len(t, assets, 1)
	require.NoError(t, c.DeleteAsset(t.Context(), asset.ID))
	assert.Equal(t, http.MethodDelete, m.lastRequest().Method)

	// GET /gw/v1/recordings/{id}
	rc, err := c.DownloadRecording(t.Context(), "rec_1")
	require.NoError(t, err)
	raw, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, []byte("RIFFmockwav"), raw)

	// POST /gw/v1/recordings/{id}/retain
	retained, err := c.RetainRecording(t.Context(), "rec_1", 24*time.Hour)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), retained.ExpiresAt, time.Minute)
	req = m.lastRequest()
	assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
	var body api.RetainRecording
	require.NoError(t, json.Unmarshal(req.Body, &body))
	assert.Equal(t, "24h0m0s", body.Retention)
}

func TestMockPathEscaping(t *testing.T) {
	m := newMockServer(t)
	c := m.client()

	// Special characters in IDs are path-escaped instead of altering the route.
	_, err := c.GetCall(t.Context(), "id/with?special#chars")
	assert.ErrorIs(t, err, sipstage.ErrNotFound)
	assert.Equal(t, "/v1/calls/id%2Fwith%3Fspecial%23chars", m.lastRequest().RawPath)
}

func TestMockClientSideValidationSkipsNetwork(t *testing.T) {
	m := newMockServer(t)
	c := m.client()

	_, err := c.GetCall(t.Context(), "")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.CallEvents(t.Context(), "")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.UploadAsset(t.Context(), "a.wav", nil)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	err = c.DeleteAsset(t.Context(), "")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.DownloadRecording(t.Context(), "")
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.RetainRecording(t.Context(), "", time.Hour)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.RetainRecording(t.Context(), "rec_1", -time.Second)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

	assert.Empty(t, m.allRequests(), "invalid inputs fail locally without issuing HTTP requests")
}

func TestMockErrorAndDecodeEdgeCases(t *testing.T) {
	t.Run("custom bearer token enforced by mock server", func(t *testing.T) {
		m := newMockServer(t, withMockToken("custom-secret-token"))
		bad := client.New(m.url(), "other-token", client.WithHTTPClient(m.srv.Client()))
		_, err := bad.ListNumbers(t.Context())
		assert.ErrorIs(t, err, sipstage.ErrUnauthorized)

		nums, err := m.client().ListNumbers(t.Context())
		require.NoError(t, err)
		assert.Empty(t, nums)
	})

	t.Run("api error with empty message still matches sentinel", func(t *testing.T) {
		m := newMockServer(t)
		m.on("GET /v1/numbers", func(w http.ResponseWriter, _ *http.Request) {
			writeAPIError(w, http.StatusForbidden, sipstage.ErrNumberForbidden.Code, "")
		})
		_, err := m.client().ListNumbers(t.Context())
		require.ErrorIs(t, err, sipstage.ErrNumberForbidden)
		assert.Contains(t, err.Error(), sipstage.ErrNumberForbidden.Code)
	})

	t.Run("plain text reverse-proxy 502 error", func(t *testing.T) {
		m := newMockServer(t)
		m.on("GET /v1/numbers", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream unavailable")
		})
		_, err := m.client().ListNumbers(t.Context())
		require.Error(t, err)
		assert.ErrorContains(t, err, "status 502")
		assert.ErrorContains(t, err, "upstream unavailable")
	})

	t.Run("plain text 401 and 404 map to sentinel errors", func(t *testing.T) {
		m := newMockServer(t)
		m.on("GET /v1/numbers", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		_, err := m.client().ListNumbers(t.Context())
		assert.ErrorIs(t, err, sipstage.ErrUnauthorized)

		m.on("GET /v1/calls/{id}", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		_, err = m.client().GetCall(t.Context(), "c_any")
		assert.ErrorIs(t, err, sipstage.ErrNotFound)
	})

	t.Run("malformed json body on 200 fails cleanly", func(t *testing.T) {
		m := newMockServer(t)
		m.on("GET /v1/numbers", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{not json")
		})
		_, err := m.client().ListNumbers(t.Context())
		require.Error(t, err)
		assert.ErrorContains(t, err, "decode")
	})

	t.Run("unknown event type in call events fails cleanly", func(t *testing.T) {
		m := newMockServer(t)
		m.on("GET /v1/calls/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, api.EventList{
				Events: []json.RawMessage{json.RawMessage(`{"type":"future.event","seq":1}`)},
			})
		})
		_, err := m.client().CallEvents(t.Context(), "c_1")
		require.Error(t, err)
		assert.ErrorContains(t, err, "unknown event type")
	})

	t.Run("context cancellation aborts in-flight request", func(t *testing.T) {
		m := newMockServer(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		m.on("GET /v1/numbers", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		_, err := m.client().ListNumbers(ctx)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestMockAdminEndpoints(t *testing.T) {
	m := newMockServer(t)
	adm := m.admin()

	h, err := adm.Health(t.Context())
	require.NoError(t, err)
	assert.Equal(t, api.StatusOK, h.Status)

	r, err := adm.Ready(t.Context())
	require.NoError(t, err)
	assert.Equal(t, api.StatusReady, r.Status)

	// 503 starting still returns the decoded status alongside the error.
	m.mu.Lock()
	m.ready = api.Status{Status: api.StatusStarting}
	m.readyCode = http.StatusServiceUnavailable
	m.mu.Unlock()
	r, err = adm.Ready(t.Context())
	require.Error(t, err)
	assert.Equal(t, api.StatusStarting, r.Status)
	assert.ErrorContains(t, err, "status 503")

	v, err := adm.Version(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "v0.0.1-test", v.Version)

	metrics, err := adm.Metrics(t.Context())
	require.NoError(t, err)
	assert.Contains(t, metrics, `sipstage_sessions_active{region="mock"} 0`)

	m.on("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "scrape failed")
	})
	_, err = adm.Metrics(t.Context())
	require.Error(t, err)
	assert.ErrorContains(t, err, "status 500")
}
