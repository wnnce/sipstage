package store

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestHistoryFollowsCallEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHistory(time.Hour)
		h.Observe("probe", "s1", &sipstage.NumberReserved{}) // not call-scoped
		h.Observe("probe", "s1", &sipstage.MediaStats{EventHeader: sipstage.EventHeader{CallID: "c0"}})
		h.Observe("probe", "s1", &sipstage.CallIncoming{
			EventHeader: sipstage.EventHeader{CallID: "c1"},
			CallInfo:    sipstage.CallInfo{ID: "c1", Number: "9001"},
		})
		time.Sleep(time.Second)
		h.Observe("probe", "s1", &sipstage.CallAnswered{EventHeader: sipstage.EventHeader{CallID: "c1"}, Codec: "PCMA"})
		h.Observe("probe", "s1", &sipstage.CallEnded{
			EventHeader: sipstage.EventHeader{CallID: "c1"}, Cause: sipstage.CauseRemoteHangup, Duration: time.Second,
		})

		require.Equal(t, 1, h.Len(), "events of unknown calls are ignored")
		calls := h.List(CallFilter{Owner: "probe", Number: "9001"})
		require.Len(t, calls, 1)
		assert.Equal(t, "PCMA", calls[0].Codec)
		assert.Equal(t, sipstage.CauseRemoteHangup, calls[0].Cause)
		assert.Equal(t, time.Second, calls[0].AnsweredAt.Sub(calls[0].StartedAt))
		assert.Empty(t, h.List(CallFilter{Owner: "someone-else"}))

		_, events, ok := h.Get("probe", "c1")
		require.True(t, ok)
		assert.Len(t, events, 3)
		_, _, ok = h.Get("someone-else", "c1")
		assert.False(t, ok)

		time.Sleep(30 * time.Minute)
		assert.Zero(t, h.Sweep())
		time.Sleep(time.Hour)
		assert.Equal(t, 1, h.Sweep())
	})
}

func TestHistoryRecordsOutboundCalls(t *testing.T) {
	h := NewHistory(time.Hour)
	h.Observe("probe", "s1", &sipstage.CallDialing{
		EventHeader: sipstage.EventHeader{CallID: "c1"},
		CallInfo:    sipstage.CallInfo{ID: "c1", Direction: sipstage.DirectionOutbound, Number: "echo-test"},
	})
	h.Observe("probe", "s1", &sipstage.CallEnded{EventHeader: sipstage.EventHeader{CallID: "c1"}, Cause: sipstage.CauseNoAnswer})
	calls := h.List(CallFilter{Owner: "probe"})
	require.Len(t, calls, 1)
	assert.Equal(t, sipstage.DirectionOutbound, calls[0].Info.Direction)
	assert.Equal(t, sipstage.CauseNoAnswer, calls[0].Cause)
}

func TestRecordingsLifecycle(t *testing.T) {
	dir := t.TempDir()
	r, err := OpenRecordings(dir, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	rec, err := r.CreateRecording("probe", "c1", time.Hour)
	require.NoError(t, err)
	_, err = rec.Write([]byte("RIFF"))
	require.NoError(t, err)
	_, _, err = r.Get("probe", rec.ID())
	require.ErrorIs(t, err, sipstage.ErrNotFound, "not visible before commit")
	require.NoError(t, rec.Commit(3*time.Second))

	info, path, err := r.Get("probe", rec.ID())
	require.NoError(t, err)
	assert.Equal(t, 3*time.Second, info.Duration)
	assert.FileExists(t, path)
	_, _, err = r.Get("other", rec.ID())
	assert.ErrorIs(t, err, sipstage.ErrNotFound)

	retained, err := r.Retain("probe", rec.ID(), 48*time.Hour)
	require.NoError(t, err)
	assert.True(t, retained.ExpiresAt.After(time.Now().Add(47*time.Hour)))

	// Metadata survives a restart.
	reopened, err := OpenRecordings(dir, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	_, _, err = reopened.Get("probe", rec.ID())
	require.NoError(t, err)
	assert.Zero(t, reopened.Sweep())

	aborted, err := r.CreateRecording("probe", "c2", time.Hour)
	require.NoError(t, err)
	aborted.Abort()
	assert.NoFileExists(t, filepath.Join(dir, aborted.ID()+".wav"))
}

func TestRecordingsSweep(t *testing.T) {
	r, err := OpenRecordings(t.TempDir(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	rec, err := r.CreateRecording("probe", "c1", time.Nanosecond)
	require.NoError(t, err)
	require.NoError(t, rec.Commit(time.Second))
	time.Sleep(time.Millisecond)
	assert.Equal(t, 1, r.Sweep())
	_, _, err = r.Get("probe", rec.ID())
	assert.ErrorIs(t, err, sipstage.ErrNotFound)
}

func wavBytes(t *testing.T, rate, channels int, samples []int16) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.wav")
	f, err := os.Create(path)
	require.NoError(t, err)
	w, err := audio.NewWAVWriter(f, audio.WAVFormat{Rate: rate, Channels: channels})
	require.NoError(t, err)
	require.NoError(t, w.Write(samples))
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func TestAssetsKeepTheirRate(t *testing.T) {
	a, err := OpenAssets(t.TempDir())
	require.NoError(t, err)

	tone16k := audio.Tone(440, time.Second, audio.Rate16k, 8000)
	info, err := a.Put("probe", "prompt.wav", bytes.NewReader(wavBytes(t, audio.Rate16k, 1, tone16k)))
	require.NoError(t, err)
	assert.Equal(t, time.Second, info.Duration)

	clip, err := a.LoadAsset("probe", info.ID)
	require.NoError(t, err)
	assert.Equal(t, audio.Rate16k, clip.Rate)
	assert.Equal(t, tone16k, clip.Samples)
	_, err = a.LoadAsset("other", info.ID)
	assert.ErrorIs(t, err, sipstage.ErrNotFound)
	assert.Len(t, a.List("probe"), 1)

	_, err = a.Put("probe", "stereo.wav", bytes.NewReader(wavBytes(t, audio.Rate8k, 2, []int16{1, 2})))
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = a.Put("probe", "junk", io.LimitReader(bytes.NewReader(make([]byte, 100)), 100))
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)

	require.NoError(t, a.Delete("probe", info.ID))
	assert.Empty(t, a.List("probe"))
}

// Metadata is replaced through a temporary file that the loader ignores, and
// updates never touch values a reader already holds.
func TestFileStoreSavesAtomicallyAndCopies(t *testing.T) {
	dir := t.TempDir()
	s, err := openFileStore[AssetInfo](dir)
	require.NoError(t, err)
	require.NoError(t, s.save("a_1", AssetInfo{ID: "a_1", Name: "first"}))

	held, ok := s.get("a_1")
	require.True(t, ok)
	updated, err := s.update("a_1", func(m *AssetInfo) { m.Name = "second" })
	require.NoError(t, err)
	assert.Equal(t, "second", updated.Name)
	assert.Equal(t, "first", held.Name, "a copy taken before the update is unchanged")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "a_2.json.tmp"), []byte("{half"), 0o600))
	reopened, err := openFileStore[AssetInfo](dir)
	require.NoError(t, err, "a leftover temporary file does not stop the start")
	got, ok := reopened.get("a_1")
	require.True(t, ok)
	assert.Equal(t, "second", got.Name)
	_, ok = reopened.get("a_2")
	assert.False(t, ok)
}
