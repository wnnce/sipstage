// Package local runs the sipstage platform inside the calling process and
// exposes it as a sipstage.Platform. Business programs use it to embed the
// platform; pkg/client is the remote equivalent.
package local

import (
	"context"
	"io"
	"log/slog"
	"net/netip"

	"github.com/wnnce/sipstage/internal/app"
	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Config is the platform configuration, as in configs/sipd.example.yaml.
type Config = config.Config

// LoadConfig reads a configuration file, expanding ${ENV} references.
func LoadConfig(path string) (Config, error) { return config.Load(path) }

// ParseConfig decodes configuration YAML using lookup for ${ENV} references.
func ParseConfig(raw []byte, lookup func(string) (string, bool)) (Config, error) {
	return config.Parse(raw, lookup)
}

// Platform is an in-process platform.
type Platform struct {
	app       *app.App
	principal engine.Principal
}

var _ sipstage.Platform = (*Platform)(nil)

// Options adjust an in-process platform.
type Options struct {
	// Owner names sessions in logs and history. Defaults to "local".
	Owner string
	// Numbers restricts what sessions may reserve. Defaults to everything.
	Numbers []string
	// DialTargets restricts the hosts sessions may call. Defaults to everything.
	DialTargets []string
}

// Start runs the platform until ctx is done. Call Close to wait for it.
func Start(ctx context.Context, cfg Config, log *slog.Logger, opts Options) (*Platform, error) {
	if opts.Owner == "" {
		opts.Owner = "local"
	}
	if len(opts.Numbers) == 0 {
		opts.Numbers = []string{"*"}
	}
	if len(opts.DialTargets) == 0 {
		opts.DialTargets = []string{"*"}
	}
	a, err := app.Start(ctx, cfg, log)
	if err != nil {
		return nil, err
	}
	return &Platform{app: a, principal: engine.Principal{Name: opts.Owner, Numbers: opts.Numbers, DialTargets: opts.DialTargets}}, nil
}

// Open implements sipstage.Platform.
func (p *Platform) Open(ctx context.Context, opts sipstage.SessionOptions) (sipstage.Session, error) {
	return p.app.Engine.Open(ctx, p.principal, opts)
}

// SIPAddr returns the address the platform receives SIP on over a transport
// (sipstage.TransportUDP, TCP or TLS), or the zero value if it does not
// listen on it.
func (p *Platform) SIPAddr(transport string) netip.AddrPort { return p.app.SIP.Addr(transport) }

// PutAsset stores a mono 8 or 16 kHz WAV for Call.Play and returns its ID.
func (p *Platform) PutAsset(name string, wav io.Reader) (string, error) {
	info, err := p.app.Assets.Put(p.principal.Name, name, wav)
	return info.ID, err
}

// Close ends every session and waits for the platform to stop.
func (p *Platform) Close() { p.app.Close() }
