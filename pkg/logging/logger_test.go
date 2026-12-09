package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decode parses one JSON log record.
func decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var rec map[string]any
	require.NoError(t, json.Unmarshal(data, &rec), "record %q", data)
	return rec
}

func TestContextAttrsAreAdded(t *testing.T) {
	var buf bytes.Buffer
	logger, closer, err := newLogger(Config{Console: true, Format: FormatJSON, Level: "INFO"}, &buf)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	ctx := With(t.Context(), "call_id", "c-1")
	ctx = WithAttrs(ctx, slog.String("number", "91234567890"))
	logger.With("component", "uas").InfoContext(ctx, "invite")

	rec := decode(t, buf.Bytes())
	assert.Equal(t, "c-1", rec["call_id"])
	assert.Equal(t, "91234567890", rec["number"])
	assert.Equal(t, "uas", rec["component"])
}

func TestWithAttrs(t *testing.T) {
	t.Run("does not mutate the parent", func(t *testing.T) {
		parent := With(t.Context(), "a", "1")
		child := With(parent, "b", "2")
		assert.Len(t, Attrs(parent), 1)
		assert.Len(t, Attrs(child), 2)
	})
	t.Run("nothing to attach keeps the context", func(t *testing.T) {
		ctx := t.Context()
		assert.Equal(t, ctx, WithAttrs(ctx))
		assert.Empty(t, Attrs(ctx))
	})
}

func TestParseLevel(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want slog.Level
	}{
		{"DEBUG", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{" Warn ", slog.LevelWarn},
		{"WARNING", slog.LevelWarn},
		{"error", slog.LevelError},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseLevel(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for _, in := range []string{"", "verbose", "fatal"} {
		t.Run("invalid "+in, func(t *testing.T) {
			_, err := ParseLevel(in)
			assert.Error(t, err)
		})
	}
}

func TestApplyDefaults(t *testing.T) {
	t.Run("no sink falls back to the console", func(t *testing.T) {
		var cfg Config
		cfg.ApplyDefaults()
		assert.True(t, cfg.Console)
		assert.Equal(t, FormatJSON, cfg.Format)
		assert.Equal(t, "INFO", cfg.Level)
		assert.Equal(t, Default().File.FileName, cfg.File.FileName)
	})
	t.Run("file only stays file only", func(t *testing.T) {
		cfg := Config{File: FileConfig{Enabled: true, MaxSizeMB: 5}}
		cfg.ApplyDefaults()
		assert.False(t, cfg.Console)
		assert.Equal(t, 5, cfg.File.MaxSizeMB, "set values are kept")
		assert.Equal(t, Default().File.MaxBackups, cfg.File.MaxBackups)
	})
}

func TestLevelFiltering(t *testing.T) {
	logger, closer, err := newLogger(Config{Console: true, Level: "warn"}, io.Discard)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	assert.False(t, logger.Enabled(t.Context(), slog.LevelInfo), "INFO is disabled at WARN")
	assert.True(t, logger.Enabled(t.Context(), slog.LevelError))
}

func TestInvalidConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"level":  {Console: true, Level: "verbose"},
		"format": {Console: true, Format: "xml"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := newLogger(cfg, io.Discard)
			assert.Error(t, err)
		})
	}
}

func TestTextFormat(t *testing.T) {
	var buf bytes.Buffer
	logger, _, err := newLogger(Config{Console: true, Format: FormatText}, &buf)
	require.NoError(t, err)
	logger.InfoContext(With(t.Context(), "owner", "demo"), "ready")
	assert.Contains(t, buf.String(), "msg=ready")
	assert.Contains(t, buf.String(), "owner=demo")
}

func TestFileSink(t *testing.T) {
	dir := t.TempDir()
	logger, closer, err := newLogger(Config{File: FileConfig{Enabled: true, Directory: dir}}, io.Discard)
	require.NoError(t, err)
	logger.Info("hello")
	require.NoError(t, closer.Close())

	data, err := os.ReadFile(filepath.Join(dir, "sipstage.log"))
	require.NoError(t, err)
	assert.Equal(t, "hello", decode(t, data)["msg"])
}

func TestFileSinkDirectoryError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "taken")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, _, err := newLogger(Config{File: FileConfig{Enabled: true, Directory: filepath.Join(file, "logs")}}, io.Discard)
	assert.ErrorContains(t, err, "logging: create log directory")
}

// With both sinks enabled every record, its group and its context attributes
// reach the console and the file.
func TestConsoleAndFile(t *testing.T) {
	var console bytes.Buffer
	dir := t.TempDir()
	logger, closer, err := newLogger(Config{Console: true, File: FileConfig{Enabled: true, Directory: dir}}, &console)
	require.NoError(t, err)

	ctx := With(t.Context(), "session_id", "s-1")
	logger.WithGroup("sip").With("transport", "udp").InfoContext(ctx, "listening", "port", 5060)
	require.NoError(t, closer.Close())

	file, err := os.ReadFile(filepath.Join(dir, "sipstage.log"))
	require.NoError(t, err)
	for name, data := range map[string][]byte{"console": console.Bytes(), "file": file} {
		t.Run(name, func(t *testing.T) {
			rec := decode(t, data)
			assert.Equal(t, "listening", rec["msg"])
			group, ok := rec["sip"].(map[string]any)
			require.True(t, ok, "record %v", rec)
			assert.Equal(t, "udp", group["transport"])
			assert.InDelta(t, 5060, group["port"], 0)
			assert.Equal(t, "s-1", group["session_id"], "context attributes join the open group")
		})
	}
}

// multiHandler hands a record only to the handlers enabled for its level.
func TestMultiHandlerLevels(t *testing.T) {
	var debug, warn bytes.Buffer
	h := multiHandler{
		slog.NewJSONHandler(&debug, &slog.HandlerOptions{Level: slog.LevelDebug}),
		slog.NewJSONHandler(&warn, &slog.HandlerOptions{Level: slog.LevelWarn}),
	}
	logger := slog.New(h)

	assert.True(t, h.Enabled(context.Background(), slog.LevelDebug))
	assert.False(t, multiHandler{}.Enabled(context.Background(), slog.LevelError))

	logger.Info("info")
	logger.Warn("warn")
	assert.Equal(t, 2, bytes.Count(debug.Bytes(), []byte("\n")))
	assert.Equal(t, 1, bytes.Count(warn.Bytes(), []byte("\n")))
	assert.Equal(t, "warn", decode(t, warn.Bytes())["msg"])
}
