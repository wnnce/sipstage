package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// fileStore keeps objects as <dir>/<id>.wav with metadata in <dir>/<id>.json.
// Metadata is loaded at startup and kept in memory. Stored metadata is never
// modified in place: readers get copies and updates replace the whole value.
type fileStore[M any] struct {
	dir string

	mu   sync.Mutex
	meta map[string]*M
}

func openFileStore[M any](dir string) (*fileStore[M], error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("store: create %s: %w", dir, err)
	}
	s := &fileStore[M]{dir: dir, meta: make(map[string]*M)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("store: read %s: %w", dir, err)
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: name comes from our own directory listing
		if err != nil {
			return nil, fmt.Errorf("store: read %s: %w", e.Name(), err)
		}
		var m M
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("store: decode %s: %w", e.Name(), err)
		}
		s.meta[id] = &m
	}
	return s, nil
}

func (s *fileStore[M]) dataPath(id string) string { return filepath.Join(s.dir, id+".wav") }
func (s *fileStore[M]) metaPath(id string) string { return filepath.Join(s.dir, id+".json") }

// save writes the metadata of id and remembers it. The file is replaced
// atomically, so a crash never leaves half a file that would stop the next
// start.
func (s *fileStore[M]) save(id string, m M) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("store: encode %s: %w", id, err)
	}
	tmp := s.metaPath(id) + ".tmp" // not *.json, so never loaded
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("store: write %s: %w", id, err)
	}
	if err := os.Rename(tmp, s.metaPath(id)); err != nil {
		return fmt.Errorf("store: replace %s: %w", id, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta[id] = &m
	return nil
}

// get returns a copy of the metadata of id.
func (s *fileStore[M]) get(id string) (M, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.meta[id]
	if !ok {
		var zero M
		return zero, false
	}
	return *m, true
}

// update applies fn to a copy of the metadata of id and persists the result.
func (s *fileStore[M]) update(id string, fn func(*M)) (M, error) {
	m, ok := s.get(id)
	if !ok {
		return m, fs.ErrNotExist
	}
	fn(&m)
	return m, s.save(id, m)
}

func (s *fileStore[M]) list(keep func(*M) bool) []M {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []M
	for _, m := range s.meta {
		if keep(m) {
			out = append(out, *m)
		}
	}
	return out
}

// remove deletes the data and metadata of id.
func (s *fileStore[M]) remove(id string) error {
	s.mu.Lock()
	delete(s.meta, id)
	s.mu.Unlock()
	return errors.Join(
		ignoreNotExist(os.Remove(s.dataPath(id))),
		ignoreNotExist(os.Remove(s.metaPath(id))),
	)
}

func ignoreNotExist(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func newID(prefix string) string { return prefix + "_" + rand.Text()[:16] }
