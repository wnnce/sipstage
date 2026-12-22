package client_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/siptest"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/client"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestResolveEndpoints(t *testing.T) {
	cases := []struct {
		in       string
		wantWS   string
		wantHTTP string
	}{
		{"ws://127.0.0.1:8080/v1/ws", "ws://127.0.0.1:8080/v1/ws", "http://127.0.0.1:8080"},
		{"wss://sip.example.com/v1/ws", "wss://sip.example.com/v1/ws", "https://sip.example.com"},
		{"http://127.0.0.1:8080", "ws://127.0.0.1:8080/v1/ws", "http://127.0.0.1:8080"},
		{"http://127.0.0.1:8080/", "ws://127.0.0.1:8080/v1/ws", "http://127.0.0.1:8080"},
		{"https://sip.example.com/v1", "wss://sip.example.com/v1/ws", "https://sip.example.com"},
		{"https://sip.example.com/gw/v1/ws", "wss://sip.example.com/gw/v1/ws", "https://sip.example.com/gw"},
		{"https://sip.example.com/gw", "wss://sip.example.com/gw/v1/ws", "https://sip.example.com/gw"},
	}
	for _, tc := range cases {
		ws, httpBase := client.ResolveEndpoints(tc.in)
		assert.Equal(t, tc.wantWS, ws, tc.in)
		assert.Equal(t, tc.wantHTTP, httpBase, tc.in)
	}
}

func makeMonoWAV(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tone.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	w, err := audio.NewWAVWriter(f, audio.WAVFormat{Rate: audio.Rate8k, Channels: 1})
	require.NoError(t, err)
	require.NoError(t, w.Write(audio.Tone(1000, 100*time.Millisecond, audio.Rate8k, 8000)))
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

// One Client constructed from an HTTP base URL drives both WebSocket sessions
// and every consumer REST endpoint (numbers, calls, events, assets, recordings).
func TestRESTClientEndToEnd(t *testing.T) {
	p := startServer(t)

	// Construct Client from the HTTP base URL (p.api) instead of ws://.../v1/ws.
	c := client.New(p.api, token, client.WithHTTPClient(httpClient))

	// Assets: upload, list, delete, and error checks.
	wav := makeMonoWAV(t)
	uploaded, err := c.UploadAsset(t.Context(), "greeting.wav", bytes.NewReader(wav))
	require.NoError(t, err)
	assert.NotEmpty(t, uploaded.ID)
	assert.Equal(t, "greeting.wav", uploaded.Name)
	assert.Equal(t, 100*time.Millisecond, uploaded.Duration)

	assets, err := c.ListAssets(t.Context())
	require.NoError(t, err)
	require.Len(t, assets, 1)
	assert.Equal(t, uploaded.ID, assets[0].ID)

	_, err = c.UploadAsset(t.Context(), "bad.wav", bytes.NewReader([]byte("not a wav")))
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

	// Run a call through the same Client so numbers, calls, events and recordings exist.
	caller := siptest.NewCaller(t)
	s, err := c.Open(t.Context(), sipstage.SessionOptions{Audio: sipstage.AudioNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	events := record(s)

	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)

	// Numbers: list live reservations.
	nums, err := c.ListNumbers(t.Context())
	require.NoError(t, err)
	require.Len(t, nums, 1)
	assert.Equal(t, r.Number, nums[0].Number)
	assert.Equal(t, s.ID(), nums[0].SessionID)

	done := make(chan *siptest.Call, 1)
	go func() {
		sc, ierr := caller.Invite(t.Context(), p.srv.SIP.Addr(sipstage.TransportUDP), r.Number)
		require.NoError(t, ierr)
		done <- sc
	}()

	incoming := events.waitFor(t, sipstage.KindCallIncoming).(*sipstage.CallIncoming)
	call, ok := s.Call(incoming.CallID)
	require.True(t, ok)
	require.NoError(t, call.Answer(t.Context()))
	<-done

	require.NoError(t, call.StartRecording(t.Context(), sipstage.RecordRequest{}))
	require.NoError(t, call.Play(t.Context(), sipstage.PlayRequest{AssetID: uploaded.ID}))
	events.waitFor(t, sipstage.KindMediaPlayDone)
	require.NoError(t, call.StopRecording(t.Context()))
	recEv := events.waitFor(t, sipstage.KindRecordingReady).(*sipstage.RecordingReady)
	require.NoError(t, call.Hangup(t.Context()))
	events.waitFor(t, sipstage.KindCallEnded)

	// Calls: list (with filter & limit), get, and decoded event log.
	calls, err := c.ListCalls(t.Context(), client.ListCallsOptions{Number: r.Number, Limit: 10})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Equal(t, incoming.CallID, calls[0].ID)
	assert.Equal(t, sipstage.CauseLocalHangup, calls[0].Cause)

	gotCall, err := c.GetCall(t.Context(), incoming.CallID)
	require.NoError(t, err)
	assert.Equal(t, incoming.CallID, gotCall.ID)

	callEvents, err := c.CallEvents(t.Context(), incoming.CallID)
	require.NoError(t, err)
	require.NotEmpty(t, callEvents)
	_, ok = callEvents[0].(*sipstage.CallIncoming)
	assert.True(t, ok, "first call event decoded as *sipstage.CallIncoming")

	_, err = c.GetCall(t.Context(), "c_missing")
	assert.ErrorIs(t, err, sipstage.ErrNotFound)

	// Recordings: download WAV and extend retention.
	rc, err := c.DownloadRecording(t.Context(), recEv.RecordingID)
	require.NoError(t, err)
	recBytes, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	format, _, err := audio.ReadWAV(bytes.NewReader(recBytes))
	require.NoError(t, err)
	assert.Equal(t, 2, format.Channels)

	retained, err := c.RetainRecording(t.Context(), recEv.RecordingID, 48*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, recEv.RecordingID, retained.ID)
	assert.True(t, retained.Ready)
	assert.WithinDuration(t, time.Now().Add(48*time.Hour), retained.ExpiresAt, time.Minute)

	_, err = c.RetainRecording(t.Context(), recEv.RecordingID, 0)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

	// Delete asset and confirm it is gone.
	require.NoError(t, c.DeleteAsset(t.Context(), uploaded.ID))
	assert.ErrorIs(t, c.DeleteAsset(t.Context(), uploaded.ID), sipstage.ErrNotFound)

	// Auth error maps to sipstage.ErrUnauthorized.
	badClient := client.New(p.api, "wrong-token-0123456789", client.WithHTTPClient(httpClient))
	_, err = badClient.ListNumbers(t.Context())
	assert.ErrorIs(t, err, sipstage.ErrUnauthorized)
}

func TestAdminClient(t *testing.T) {
	p := startServer(t)
	adm := client.NewAdmin(p.admin, httpClient)

	h, err := adm.Health(t.Context())
	require.NoError(t, err)
	assert.Equal(t, api.StatusOK, h.Status)

	r, err := adm.Ready(t.Context())
	require.NoError(t, err)
	assert.Equal(t, api.StatusReady, r.Status)

	v, err := adm.Version(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, v.Version)
	assert.NotEmpty(t, v.GoVersion)

	m, err := adm.Metrics(t.Context())
	require.NoError(t, err)
	assert.Contains(t, m, `sipstage_sessions_active{region="test"} 0`)
}
