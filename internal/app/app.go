// Package app assembles the platform: stores, media, engine and SIP. It is
// shared by cmd/sipd and pkg/sipstage/local so both run the same wiring.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/media"
	"github.com/wnnce/sipstage/internal/sip"
	"github.com/wnnce/sipstage/internal/store"
)

// janitorInterval is how often expired history and recordings are removed.
const janitorInterval = time.Minute

// App is a running platform without the HTTP layer.
type App struct {
	Config     config.Config
	Engine     *engine.Engine
	SIP        *sip.Server
	History    *store.History
	Recordings *store.Recordings
	Assets     *store.Assets

	log     *slog.Logger
	wg      sync.WaitGroup
	stopSIP context.CancelFunc
}

// Start builds every component and starts listening for SIP. The platform
// runs until ctx is done; call Close to wait for a clean shutdown.
func Start(ctx context.Context, cfg config.Config, log *slog.Logger) (*App, error) {
	history := store.NewHistory(cfg.Storage.HistoryRetention)
	recordings, err := store.OpenRecordings(filepath.Join(cfg.Storage.Dir, "recordings"), log)
	if err != nil {
		return nil, err
	}
	assets, err := store.OpenAssets(filepath.Join(cfg.Storage.Dir, "assets"))
	if err != nil {
		return nil, err
	}
	mediaFactory, err := media.NewFactory(cfg.Media, log)
	if err != nil {
		return nil, err
	}

	// SIP and the engine depend on each other: SIP hands INVITEs to the
	// engine, the engine dials through SIP. SIP is built first and only
	// starts delivering INVITEs after Start, by which time eng is set.
	sipServer, err := sip.New(cfg.SIP, log)
	if err != nil {
		return nil, err
	}
	eng, err := engine.New(ctx, cfg.Engine(), engine.Deps{
		Media:      mediaFactory,
		Dialer:     sipServer,
		Registrar:  sipServer,
		Assets:     assets,
		Recordings: recordings,
		Observer:   history,
		Logger:     log,
	})
	if err != nil {
		return nil, err
	}
	// The SIP socket must outlive the engine: closing sessions sends BYEs
	// through it. Close stops it after the engine has finished.
	sipCtx, stopSIP := context.WithCancel(context.WithoutCancel(ctx))
	if err := sipServer.Start(sipCtx, func(d *sip.Dialog) { eng.HandleInvite(d) }); err != nil {
		stopSIP()
		eng.Close()
		return nil, fmt.Errorf("app: %w", err)
	}

	a := &App{
		Config:     cfg,
		Engine:     eng,
		SIP:        sipServer,
		History:    history,
		Recordings: recordings,
		Assets:     assets,
		log:        log,
		stopSIP:    stopSIP,
	}
	a.wg.Go(func() { a.janitor(ctx) })
	log.InfoContext(ctx, "platform started",
		"sip_transports", len(cfg.SIP.Transports), "rtp_ports", fmt.Sprintf("%d-%d", cfg.Media.PortMin, cfg.Media.PortMax),
		"storage", cfg.Storage.Dir)
	return a, nil
}

// Close ends every session (sending BYE for answered calls), then stops the
// SIP listener and waits for background work.
func (a *App) Close() {
	a.Engine.Close()
	a.stopSIP()
	a.wg.Wait()
}

func (a *App) janitor(ctx context.Context) {
	t := time.NewTicker(janitorInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			calls := a.History.Sweep()
			recs := a.Recordings.Sweep()
			if calls > 0 || recs > 0 {
				a.log.InfoContext(ctx, "expired data removed", "calls", calls, "recordings", recs)
			}
		}
	}
}
