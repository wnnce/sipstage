// Package config loads and validates the sipd configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/media"
	"github.com/wnnce/sipstage/internal/sip"
	"github.com/wnnce/sipstage/pkg/envsubst"
	"github.com/wnnce/sipstage/pkg/logging"
)

// Config is the root of the sipd configuration file.
type Config struct {
	// Region identifies this deployment in logs and metrics (e.g. cn-north, us-west).
	Region  string         `yaml:"region"`
	Log     logging.Config `yaml:"log"`
	Admin   Admin          `yaml:"admin"`
	API     API            `yaml:"api"`
	SIP     sip.Config     `yaml:"sip"`
	Media   media.Config   `yaml:"media"`
	Numbers Numbers        `yaml:"numbers"`
	Calls   Calls          `yaml:"calls"`
	Storage Storage        `yaml:"storage"`
}

// Admin configures the operational HTTP listener (health, readiness, version, metrics).
type Admin struct {
	Listen string `yaml:"listen"`
}

// API configures the consumer-facing HTTP and WebSocket listener.
type API struct {
	Listen string  `yaml:"listen"`
	Tokens []Token `yaml:"tokens"`
}

// Token authenticates one consumer.
type Token struct {
	// Token is the bearer secret; reference it as ${ENV}.
	Token string `yaml:"token"`
	// Owner names the consumer; numbers, calls and files are isolated by owner.
	Owner string `yaml:"owner"`
	// Numbers lists the patterns the owner may reserve ("9*", "031186778285", "*").
	Numbers []string `yaml:"numbers"`
	// DialTargets lists the hosts the owner may call ("198.51.100.187", "10.*", "*").
	DialTargets []string `yaml:"dial_targets"`
}

// Numbers is the numbers section, the YAML form of engine.NumbersConfig.
type Numbers struct {
	Prefix     string        `yaml:"prefix"`
	Digits     int           `yaml:"digits"`
	DefaultTTL time.Duration `yaml:"default_ttl"`
	MaxTTL     time.Duration `yaml:"max_ttl"`
	MaxActive  int           `yaml:"max_active"`
}

// Validate implements the section check.
func (n Numbers) Validate() error { return engine.NumbersConfig(n).Validate() }

// Calls is the calls section, the YAML form of engine.CallsConfig.
type Calls struct {
	MaxDuration        time.Duration `yaml:"max_duration"`
	MediaTimeout       time.Duration `yaml:"media_timeout"`
	StatsInterval      time.Duration `yaml:"stats_interval"`
	RTCPInterval       time.Duration `yaml:"rtcp_interval"`
	EventBuffer        int           `yaml:"event_buffer"`
	FrameBuffer        int           `yaml:"frame_buffer"`
	RecordingRetention time.Duration `yaml:"recording_retention"`
}

// Validate implements the section check.
func (c Calls) Validate() error { return engine.CallsConfig(c).Validate() }

// Engine returns the engine configuration.
func (c Config) Engine() engine.Config {
	return engine.Config{
		Numbers: engine.NumbersConfig(c.Numbers),
		Calls:   engine.CallsConfig(c.Calls),
		SRTP:    c.SIP.SRTPModes(),
	}
}

// Storage configures where files and history are kept.
type Storage struct {
	Dir              string        `yaml:"dir"`
	HistoryRetention time.Duration `yaml:"history_retention"`
}

// Default returns a configuration with every default applied.
func Default() Config {
	return Config{
		Log:     logging.Default(),
		Admin:   Admin{Listen: ":9090"},
		API:     API{Listen: ":8080"},
		SIP:     sip.DefaultConfig(),
		Media:   media.DefaultConfig(),
		Numbers: Numbers(engine.DefaultNumbersConfig()),
		Calls:   Calls(engine.DefaultCallsConfig()),
		Storage: Storage{Dir: "data", HistoryRetention: 24 * time.Hour},
	}
}

// Load reads path, expands ${VAR} references from the environment, decodes it
// over the defaults and validates the result. Unknown keys are rejected.
// A referenced variable that is unset is an error, so secrets are never
// silently replaced with empty strings.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is supplied by the operator via -config
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Parse(raw, os.LookupEnv)
}

// Parse decodes raw YAML using lookup to resolve ${VAR} references.
// Full-line comments are left untouched so documentation may mention ${VAR}.
func Parse(raw []byte, lookup func(string) (string, bool)) (Config, error) {
	expanded, err := envsubst.Expand(raw, lookup)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) { // empty file -> defaults
		return Config{}, fmt.Errorf("config: decode: %w", err)
	}
	cfg.Log.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate reports every configuration error at once.
func (c Config) Validate() error {
	var errs []error
	if c.Region == "" {
		errs = append(errs, errors.New("config: region is required"))
	}
	if c.Admin.Listen == "" {
		errs = append(errs, errors.New("config: admin.listen is required"))
	}
	if c.API.Listen == "" {
		errs = append(errs, errors.New("config: api.listen is required"))
	}
	errs = append(errs, validateTokens(c.API.Tokens))
	if c.Storage.Dir == "" || c.Storage.HistoryRetention <= 0 {
		errs = append(errs, errors.New("config: storage.dir and storage.history_retention are required"))
	}
	for _, v := range []interface{ Validate() error }{c.Log, c.SIP, c.Media, c.Numbers, c.Calls} {
		errs = append(errs, v.Validate())
	}
	return errors.Join(errs...)
}

func validateTokens(tokens []Token) error {
	var errs []error
	seen := make(map[string]bool)
	for i, t := range tokens {
		switch {
		case len(t.Token) < 16:
			errs = append(errs, fmt.Errorf("config: api.tokens[%d].token must be at least 16 characters", i))
		case seen[t.Token]:
			errs = append(errs, fmt.Errorf("config: api.tokens[%d].token is duplicated", i))
		}
		seen[t.Token] = true
		if t.Owner == "" {
			errs = append(errs, fmt.Errorf("config: api.tokens[%d].owner is required", i))
		}
	}
	return errors.Join(errs...)
}
