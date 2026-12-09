// Command sipd runs the sipstage platform service: SIP, media, the REST and
// WebSocket API, and the admin endpoints.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wnnce/sipstage/internal/app"
	"github.com/wnnce/sipstage/internal/config"
	"github.com/wnnce/sipstage/internal/version"
	"github.com/wnnce/sipstage/pkg/logging"
)

// shutdownTimeout bounds the graceful shutdown, including BYEs for live calls.
const shutdownTimeout = 15 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sipd:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "configs/sipd.yaml", "path to the configuration file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		v := version.Get()
		fmt.Printf("sipd %s (commit %s, built %s, %s)\n", v.Version, v.Commit, v.BuildTime, v.GoVersion)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	logger, closeLog, err := logging.New(cfg.Log)
	if err != nil {
		return err
	}
	defer func() { _ = closeLog.Close() }()
	logger = logger.With("service", "sipd", "region", cfg.Region)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := app.StartServer(ctx, cfg, logger)
	if err != nil {
		return err
	}
	v := version.Get()
	logger.InfoContext(ctx, "sipd started", "version", v.Version, "commit", v.Commit)

	<-ctx.Done()
	logger.Info("shutting down", "timeout", shutdownTimeout)
	if err := srv.Shutdown(shutdownTimeout); err != nil {
		logger.Error("shutdown", "err", err)
	}
	logger.Info("stopped")
	return nil
}
