// Package media implements call media on top of diago's MediaSession: SDP
// negotiation and RTP sockets come from diago; the receive loop, the 20 ms
// send pacer, statistics, speech detection and recording live here so their
// timing is under our control.
package media

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"

	"github.com/emiago/diago/media"
	"github.com/emiago/diago/media/sdp"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Config locates the RTP sockets.
type Config struct {
	// BindIP is the local address RTP sockets listen on.
	BindIP netip.Addr `yaml:"bind_ip"`
	// PublicIP is advertised in SDP. Defaults to BindIP.
	PublicIP netip.Addr `yaml:"public_ip"`
	// PortMin and PortMax bound the RTP ports (RTCP uses port+1).
	PortMin int `yaml:"port_min"`
	PortMax int `yaml:"port_max"`
}

// DefaultConfig listens on every interface with a 10000-port range.
func DefaultConfig() Config {
	return Config{BindIP: netip.IPv4Unspecified(), PortMin: 20000, PortMax: 29999}
}

// Validate reports configuration errors.
func (c Config) Validate() error {
	if !c.BindIP.IsValid() {
		return fmt.Errorf("media: bind_ip is required")
	}
	if c.BindIP.IsUnspecified() && !c.PublicIP.IsValid() {
		return fmt.Errorf("media: public_ip is required when bind_ip is unspecified")
	}
	if c.PortMin < 1024 || c.PortMax > 65534 || c.PortMax-c.PortMin < 2 {
		return fmt.Errorf("media: need 1024 <= port_min < port_max <= 65534, got %d-%d", c.PortMin, c.PortMax)
	}
	return nil
}

// Factory creates call media.
type Factory struct {
	cfg Config
	log *slog.Logger
}

// NewFactory validates cfg and applies the port range. diago keeps the range
// in package variables, so only one Factory should exist per process.
func NewFactory(cfg Config, log *slog.Logger) (*Factory, error) {
	if !cfg.PublicIP.IsValid() {
		cfg.PublicIP = cfg.BindIP
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := usePortRange(cfg.PortMin, cfg.PortMax); err != nil {
		return nil, err
	}
	return &Factory{cfg: cfg, log: log}, nil
}

// diago keeps the RTP port range in package variables, so a process has one
// range: the first factory sets it and later ones must agree.
var portRange struct {
	sync.Mutex
	min, max int
}

func usePortRange(lo, hi int) error {
	portRange.Lock()
	defer portRange.Unlock()
	switch {
	case portRange.min == 0:
		portRange.min, portRange.max = lo, hi
		media.RTPPortStart, media.RTPPortEnd = lo, hi
		return nil
	case portRange.min != lo || portRange.max != hi:
		return fmt.Errorf("media: rtp ports %d-%d: this process already uses %d-%d, and there is one range per process",
			lo, hi, portRange.min, portRange.max)
	}
	return nil
}

// NewMedia opens an RTP/RTCP socket pair for one call.
func (f *Factory) NewMedia(ctx context.Context, opts port.MediaOptions) (port.Media, error) {
	codecs, err := sdpCodecs(opts.Codecs)
	if err != nil {
		return nil, err
	}
	ms := &media.MediaSession{
		Codecs:     codecs,
		Mode:       sdp.ModeSendrecv,
		Laddr:      net.UDPAddr{IP: f.cfg.BindIP.AsSlice()},
		ExternalIP: f.cfg.PublicIP.AsSlice(),
		RTPNAT:     1, // symmetric RTP: follow the address packets actually come from
	}
	if opts.SRTP == sipstage.SRTPOptional || opts.SRTP == sipstage.SRTPRequired {
		ms.SecureRTP = 1 // SDES (RFC 4568), AES_CM_128_HMAC_SHA1_80
	}
	if err := ms.Init(); err != nil {
		return nil, fmt.Errorf("media: open rtp sockets: %w", err)
	}
	s := newSession(ctx, ms, opts, f.log)
	f.log.DebugContext(ctx, "media opened", "local", s.LocalAddr())
	return s, nil
}

// publicAddr formats the advertised RTP address.
func publicAddr(ms *media.MediaSession) string {
	ip := ms.ExternalIP
	if ip == nil {
		ip = ms.Laddr.IP
	}
	return net.JoinHostPort(ip.String(), fmt.Sprint(ms.Laddr.Port))
}
