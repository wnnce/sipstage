package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContextAttrsAreAdded(t *testing.T) {
	var buf bytes.Buffer
	logger, closer, err := newLogger(Config{Console: true, Format: FormatJSON, Level: "INFO"}, &buf)
	if err != nil {
		t.Fatalf("newLogger: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	ctx := With(context.Background(), "call_id", "c-1")
	ctx = WithAttrs(ctx, slog.String("number", "91234567890"))
	logger.With("component", "uas").InfoContext(ctx, "invite")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("decode %q: %v", buf.String(), err)
	}
	for k, want := range map[string]string{"call_id": "c-1", "number": "91234567890", "component": "uas"} {
		if rec[k] != want {
			t.Errorf("%s = %v, want %q", k, rec[k], want)
		}
	}
}

func TestWithAttrsDoesNotMutateParent(t *testing.T) {
	parent := With(context.Background(), "a", "1")
	_ = With(parent, "b", "2")
	if got := len(Attrs(parent)); got != 1 {
		t.Fatalf("parent attrs = %d, want 1", got)
	}
}

func TestLevelFiltering(t *testing.T) {
	logger, closer, err := newLogger(Config{Console: true, Level: "warn"}, io.Discard)
	if err != nil {
		t.Fatalf("newLogger: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })
	if logger.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("INFO must be disabled at WARN")
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, cfg := range []Config{
		{Console: true, Level: "verbose"},
		{Console: true, Format: "xml"},
	} {
		if _, _, err := newLogger(cfg, io.Discard); err == nil {
			t.Errorf("expected error for %+v", cfg)
		}
	}
}

func TestFileSink(t *testing.T) {
	dir := t.TempDir()
	logger, closer, err := newLogger(Config{File: FileConfig{Enabled: true, Directory: dir}}, io.Discard)
	if err != nil {
		t.Fatalf("newLogger: %v", err)
	}
	logger.Info("hello")
	if err := closer.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "sipstage.log"))
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(data), `"msg":"hello"`) {
		t.Fatalf("log file missing record: %s", data)
	}
}
