package store

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// RecordingInfo describes a recording.
type RecordingInfo struct {
	ID        string        `json:"id"`
	Owner     string        `json:"owner"`
	CallID    string        `json:"call_id"`
	CreatedAt time.Time     `json:"created_at"`
	ExpiresAt time.Time     `json:"expires_at"`
	Duration  time.Duration `json:"duration_ns"`
	Ready     bool          `json:"ready"`
}

// Recordings stores call recordings as WAV files. It implements port.RecordingStore.
type Recordings struct {
	files *fileStore[RecordingInfo]
	log   *slog.Logger
}

// OpenRecordings loads recordings kept in dir.
func OpenRecordings(dir string, log *slog.Logger) (*Recordings, error) {
	files, err := openFileStore[RecordingInfo](dir)
	if err != nil {
		return nil, err
	}
	return &Recordings{files: files, log: log}, nil
}

// CreateRecording implements port.RecordingStore.
func (r *Recordings) CreateRecording(owner, callID string, retention time.Duration) (port.Recording, error) {
	id := newID("r")
	f, err := os.Create(r.files.dataPath(id))
	if err != nil {
		return nil, fmt.Errorf("store: create recording: %w", err)
	}
	now := time.Now()
	info := RecordingInfo{ID: id, Owner: owner, CallID: callID, CreatedAt: now, ExpiresAt: now.Add(retention)}
	return &recordingFile{File: f, store: r, info: info}, nil
}

// Get returns a ready recording of owner.
func (r *Recordings) Get(owner, id string) (RecordingInfo, string, error) {
	m, ok := r.files.get(id)
	if !ok || m.Owner != owner || !m.Ready {
		return RecordingInfo{}, "", fmt.Errorf("store: recording %s: %w", id, sipstage.ErrNotFound)
	}
	return m, r.files.dataPath(id), nil
}

// Retain extends a recording so it is kept at least d from now.
func (r *Recordings) Retain(owner, id string, d time.Duration) (RecordingInfo, error) {
	if m, ok := r.files.get(id); !ok || m.Owner != owner {
		return RecordingInfo{}, fmt.Errorf("store: recording %s: %w", id, sipstage.ErrNotFound)
	}
	info, err := r.files.update(id, func(m *RecordingInfo) {
		m.ExpiresAt = later(m.ExpiresAt, time.Now().Add(d))
	})
	if errors.Is(err, fs.ErrNotExist) {
		return RecordingInfo{}, fmt.Errorf("store: recording %s: %w", id, sipstage.ErrNotFound)
	}
	return info, err
}

// Sweep deletes expired recordings and returns how many.
func (r *Recordings) Sweep() int {
	now := time.Now()
	expired := r.files.list(func(m *RecordingInfo) bool { return !now.Before(m.ExpiresAt) })
	for _, m := range expired {
		if err := r.files.remove(m.ID); err != nil {
			r.log.Warn("delete expired recording failed", "recording_id", m.ID, "err", err)
		}
	}
	return len(expired)
}

// recordingFile is a recording being written.
type recordingFile struct {
	*os.File
	store *Recordings
	info  RecordingInfo
}

func (f *recordingFile) ID() string { return f.info.ID }

func (f *recordingFile) Commit(d time.Duration) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: close recording: %w", err)
	}
	f.info.Duration = d
	f.info.Ready = true
	return f.store.files.save(f.info.ID, f.info)
}

func (f *recordingFile) Abort() {
	_ = f.Close()
	_ = f.store.files.remove(f.info.ID)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
