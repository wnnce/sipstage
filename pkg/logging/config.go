// Package logging builds slog loggers with console and rotating-file sinks
// and carries per-request attributes through context.Context.
package logging

import (
	"fmt"
	"log/slog"
	"strings"
)

// Output formats.
const (
	FormatJSON = "json"
	FormatText = "text"
)

// Config describes where and how log records are written.
type Config struct {
	Console bool       `yaml:"console"`
	Format  string     `yaml:"format"` // json | text, console only; files are always JSON
	Level   string     `yaml:"level"`  // DEBUG | INFO | WARN | ERROR
	Source  bool       `yaml:"source"` // include file:line
	File    FileConfig `yaml:"file"`
}

// FileConfig configures the rotating file sink.
type FileConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Directory  string `yaml:"directory"`
	FileName   string `yaml:"file_name"`
	MaxSizeMB  int    `yaml:"max_size_mb"`
	MaxBackups int    `yaml:"max_backups"`
	MaxAgeDays int    `yaml:"max_age_days"`
	Compress   bool   `yaml:"compress"`
}

// Default returns the configuration used when nothing is specified.
func Default() Config {
	return Config{
		Console: true,
		Format:  FormatJSON,
		Level:   "INFO",
		File: FileConfig{
			Directory:  "data/logs",
			FileName:   "sipstage.log",
			MaxSizeMB:  100,
			MaxBackups: 10,
			MaxAgeDays: 14,
		},
	}
}

// ApplyDefaults fills zero-valued fields from Default.
func (c *Config) ApplyDefaults() {
	d := Default()
	if !c.Console && !c.File.Enabled {
		c.Console = true
	}
	if c.Format == "" {
		c.Format = d.Format
	}
	if c.Level == "" {
		c.Level = d.Level
	}
	if c.File.Directory == "" {
		c.File.Directory = d.File.Directory
	}
	if c.File.FileName == "" {
		c.File.FileName = d.File.FileName
	}
	if c.File.MaxSizeMB <= 0 {
		c.File.MaxSizeMB = d.File.MaxSizeMB
	}
	if c.File.MaxBackups <= 0 {
		c.File.MaxBackups = d.File.MaxBackups
	}
	if c.File.MaxAgeDays <= 0 {
		c.File.MaxAgeDays = d.File.MaxAgeDays
	}
}

// Validate reports configuration errors. Call after ApplyDefaults.
func (c Config) Validate() error {
	if _, err := ParseLevel(c.Level); err != nil {
		return err
	}
	switch c.Format {
	case FormatJSON, FormatText:
	default:
		return fmt.Errorf("logging: unsupported format %q", c.Format)
	}
	return nil
}

// ParseLevel converts a level name (case-insensitive) to slog.Level.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return slog.LevelDebug, nil
	case "INFO":
		return slog.LevelInfo, nil
	case "WARN", "WARNING":
		return slog.LevelWarn, nil
	case "ERROR":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("logging: unknown level %q", s)
	}
}
