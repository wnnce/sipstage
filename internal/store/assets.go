package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// MaxAssetBytes bounds an uploaded WAV.
const MaxAssetBytes = 16 << 20

// AssetInfo describes an uploaded audio file.
type AssetInfo struct {
	ID        string        `json:"id"`
	Owner     string        `json:"owner"`
	Name      string        `json:"name"`
	Duration  time.Duration `json:"duration_ns"`
	CreatedAt time.Time     `json:"created_at"`
}

// Assets stores mono audio for server-side playback at its own sample rate
// (8 or 16 kHz); the media converts it to the call's rate.
// It implements port.AssetStore.
type Assets struct {
	files *fileStore[AssetInfo]
}

// OpenAssets loads assets kept in dir.
func OpenAssets(dir string) (*Assets, error) {
	files, err := openFileStore[AssetInfo](dir)
	if err != nil {
		return nil, err
	}
	return &Assets{files: files}, nil
}

// Put stores a 16-bit PCM mono WAV at 8 or 16 kHz.
func (a *Assets) Put(owner, name string, r io.Reader) (AssetInfo, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxAssetBytes+1))
	if err != nil {
		return AssetInfo{}, fmt.Errorf("store: read asset: %w", err)
	}
	if len(raw) > MaxAssetBytes {
		return AssetInfo{}, fmt.Errorf("store: asset larger than %d bytes: %w", MaxAssetBytes, sipstage.ErrInvalidArgument)
	}
	format, samples, err := audio.ReadWAV(bytes.NewReader(raw))
	if err != nil {
		return AssetInfo{}, fmt.Errorf("store: %w: %w", sipstage.ErrInvalidArgument, err)
	}
	if format.Channels != 1 || (format.Rate != audio.Rate8k && format.Rate != audio.Rate16k) {
		return AssetInfo{}, fmt.Errorf("store: asset must be mono 8 or 16 kHz, got %d ch %d Hz: %w",
			format.Channels, format.Rate, sipstage.ErrInvalidArgument)
	}
	clip := port.Clip{Samples: samples, Rate: format.Rate}

	id := newID("a")
	if err := writeWAV(a.files.dataPath(id), clip); err != nil {
		return AssetInfo{}, err
	}
	info := AssetInfo{
		ID:        id,
		Owner:     owner,
		Name:      name,
		Duration:  clip.Duration(),
		CreatedAt: time.Now(),
	}
	if err := a.files.save(id, info); err != nil {
		_ = a.files.remove(id)
		return AssetInfo{}, err
	}
	return info, nil
}

// LoadAsset implements port.AssetStore.
func (a *Assets) LoadAsset(owner, id string) (port.Clip, error) {
	if m, ok := a.files.get(id); !ok || m.Owner != owner {
		return port.Clip{}, fmt.Errorf("store: asset %s: %w", id, sipstage.ErrNotFound)
	}
	f, err := os.Open(a.files.dataPath(id))
	if err != nil {
		return port.Clip{}, fmt.Errorf("store: open asset %s: %w", id, err)
	}
	defer func() { _ = f.Close() }()
	format, samples, err := audio.ReadWAV(f)
	if err != nil {
		return port.Clip{}, fmt.Errorf("store: read asset %s: %w", id, err)
	}
	return port.Clip{Samples: samples, Rate: format.Rate}, nil
}

// List returns the owner's assets.
func (a *Assets) List(owner string) []AssetInfo {
	return a.files.list(func(m *AssetInfo) bool { return m.Owner == owner })
}

// Delete removes an asset of owner.
func (a *Assets) Delete(owner, id string) error {
	if m, ok := a.files.get(id); !ok || m.Owner != owner {
		return fmt.Errorf("store: asset %s: %w", id, sipstage.ErrNotFound)
	}
	return a.files.remove(id)
}

func writeWAV(path string, clip port.Clip) error {
	f, err := os.Create(path) //nolint:gosec // G304: path is built from a generated ID
	if err != nil {
		return fmt.Errorf("store: create asset: %w", err)
	}
	w, err := audio.NewWAVWriter(f, audio.WAVFormat{Rate: clip.Rate, Channels: 1})
	if err == nil {
		err = w.Write(clip.Samples)
	}
	if err == nil {
		err = w.Close()
	}
	return errors.Join(err, f.Close())
}
