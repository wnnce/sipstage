package sip

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Config configures the SIP listeners.
type Config struct {
	// Transports lists the sockets SIP is received on, at most one per
	// transport. Calls are placed over the transport named in the target
	// URI, which must be listed here.
	Transports []TransportConfig `yaml:"transports"`
	// PublicIP is used in Via, Contact and From. Defaults to the listen IP.
	PublicIP netip.Addr `yaml:"public_ip"`
	// AllowedSources lists the networks SIP is accepted from. Requests from
	// anywhere else are dropped without a response. Empty allows everyone,
	// which is only sensible on a private network.
	AllowedSources []netip.Prefix `yaml:"allowed_sources"`
	// UserAgent is sent in User-Agent and Server headers.
	UserAgent string `yaml:"user_agent"`
	// SessionExpires enables RFC 4028 SIP Session Timers when positive.
	// Zero disables active session timer proposals; inbound INVITEs that
	// explicitly carry Session-Expires are still negotiated.
	SessionExpires time.Duration `yaml:"session_expires"`
	// MinSE is the RFC 4028 minimum session interval (Min-SE). Zero defaults
	// to 90s (or SessionExpires when smaller).
	MinSE time.Duration `yaml:"min_se"`
}

// TransportConfig is one SIP listener.
type TransportConfig struct {
	// Transport is udp, tcp or tls.
	Transport string `yaml:"transport"`
	// Listen is the local address, e.g. "0.0.0.0:5060".
	Listen string `yaml:"listen"`
	// SRTP is the media encryption policy for calls on this transport:
	// off (default), optional or required.
	SRTP sipstage.SRTPMode `yaml:"srtp"`

	// The fields below apply to tls only.

	// CertFile and KeyFile hold the server certificate (PEM).
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// CAFile holds the roots that servers dialed over TLS are verified
	// against (PEM). The system roots are used when empty.
	CAFile string `yaml:"ca_file"`
	// SkipVerify accepts any certificate when dialing over TLS. It is for
	// testing against servers whose certificate does not match their address.
	SkipVerify bool `yaml:"skip_verify"`
}

// DefaultConfig listens on UDP 5060.
func DefaultConfig() Config {
	return Config{
		Transports: []TransportConfig{{Transport: sipstage.TransportUDP, Listen: "0.0.0.0:5060"}},
		UserAgent:  "sipstage",
	}
}

// Validate reports configuration errors.
func (c Config) Validate() error {
	if len(c.Transports) == 0 {
		return errors.New("sip: at least one transport is required")
	}
	seen := make(map[string]bool)
	for _, t := range c.Transports {
		if err := t.validate(); err != nil {
			return err
		}
		if seen[t.Transport] {
			return fmt.Errorf("sip: transport %s is listed twice", t.Transport)
		}
		seen[t.Transport] = true
		if ap, _ := netip.ParseAddrPort(t.Listen); ap.Addr().IsUnspecified() && !c.PublicIP.IsValid() {
			return fmt.Errorf("sip: public_ip is required when %s listens on %s", t.Transport, t.Listen)
		}
	}
	if c.SessionExpires < 0 || c.MinSE < 0 {
		return errors.New("sip: session_expires and min_se must not be negative")
	}
	if c.SessionExpires > 0 && c.SessionExpires < time.Second {
		return errors.New("sip: session_expires must be at least 1s")
	}
	if c.MinSE > 0 && c.MinSE < time.Second {
		return errors.New("sip: min_se must be at least 1s")
	}
	if c.SessionExpires > 0 && c.MinSE > 0 && c.SessionExpires < c.MinSE {
		return fmt.Errorf("sip: session_expires (%s) must be >= min_se (%s)", c.SessionExpires, c.MinSE)
	}
	return nil
}

// SRTPModes returns the SRTP mode of each listed transport.
func (c Config) SRTPModes() map[string]sipstage.SRTPMode {
	modes := make(map[string]sipstage.SRTPMode, len(c.Transports))
	for _, t := range c.Transports {
		modes[t.Transport] = cmp.Or(t.SRTP, sipstage.SRTPOff)
	}
	return modes
}

func (t TransportConfig) validate() error {
	if _, ok := listeners[t.Transport]; !ok {
		return fmt.Errorf("sip: transport %q must be udp, tcp or tls", t.Transport)
	}
	if _, err := netip.ParseAddrPort(t.Listen); err != nil {
		return fmt.Errorf("sip: %s listen %q must be ip:port: %w", t.Transport, t.Listen, err)
	}
	if !t.SRTP.Valid() {
		return fmt.Errorf("sip: %s srtp %q must be off, optional or required", t.Transport, t.SRTP)
	}
	isTLS := t.Transport == sipstage.TransportTLS
	switch {
	case isTLS && (t.CertFile == "" || t.KeyFile == ""):
		return errors.New("sip: tls needs cert_file and key_file")
	case !isTLS && (t.CertFile != "" || t.KeyFile != "" || t.CAFile != "" || t.SkipVerify):
		return fmt.Errorf("sip: certificate settings apply to tls only, not %s", t.Transport)
	}
	return nil
}

// certReloader serves a TLS certificate from disk and reloads it on demand
// whenever the cert or key file changes, keeping the last valid certificate
// if a reload fails.
type certReloader struct {
	certFile string
	keyFile  string
	log      *slog.Logger

	mu       sync.Mutex
	cert     *tls.Certificate
	certMod  time.Time
	keyMod   time.Time
	certSize int64
	keySize  int64
}

func newCertReloader(certFile, keyFile string, log *slog.Logger) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile, log: log}
	if err := r.reload(); err != nil {
		return nil, fmt.Errorf("sip: load tls certificate: %w", err)
	}
	return r, nil
}

func (r *certReloader) reload() error {
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return err
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return err
	}
	if r.cert != nil &&
		ci.ModTime().Equal(r.certMod) && ci.Size() == r.certSize &&
		ki.ModTime().Equal(r.keyMod) && ki.Size() == r.keySize {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert = &pair
	r.certMod, r.certSize = ci.ModTime(), ci.Size()
	r.keyMod, r.keySize = ki.ModTime(), ki.Size()
	return nil
}

func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.cert
	if err := r.reload(); err != nil {
		if r.log != nil {
			r.log.Warn("tls certificate reload failed, keeping previous certificate", "err", err)
		}
		return prev, nil
	}
	if r.cert != prev && r.log != nil {
		r.log.Info("tls certificate reloaded", "cert_file", r.certFile)
	}
	return r.cert, nil
}

// serverTLS loads the certificate presented to TLS clients and hot-reloads it
// when the files on disk change.
func (t TransportConfig) serverTLS(log *slog.Logger) (*tls.Config, error) {
	reloader, err := newCertReloader(t.CertFile, t.KeyFile, log)
	if err != nil {
		return nil, err
	}
	return &tls.Config{GetCertificate: reloader.get, MinVersion: tls.VersionTLS12}, nil
}

// clientTLS is used when dialing TLS servers.
func (t TransportConfig) clientTLS() (*tls.Config, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: t.SkipVerify} //nolint:gosec // G402: opt-in for testing, logged at startup
	if t.CAFile == "" {
		return conf, nil
	}
	pem, err := os.ReadFile(t.CAFile)
	if err != nil {
		return nil, fmt.Errorf("sip: read ca_file: %w", err)
	}
	conf.RootCAs = x509.NewCertPool()
	if !conf.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("sip: ca_file %s has no certificates", t.CAFile)
	}
	return conf, nil
}
