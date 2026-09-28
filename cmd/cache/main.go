// Command drawbar-cache serves drawbar's artifact cache (pkg/cache) on its
// own, in the cache container of the controller's pod (#17).
//
// Job pods reach it and send it attacker-controlled input, so it runs apart
// from the controller: it holds no runner credentials, no Kubernetes token
// and no task secrets, only the cache volume and the key job tokens are
// signed with. The controller writes that key into the shared auth dir
// (cache.auth_dir) and marks tokens revoked there when their job ends; this
// process only reads it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/myers/drawbar/pkg/cache"
	"github.com/myers/drawbar/pkg/config"
	"github.com/myers/drawbar/pkg/version"
)

// keyWait bounds how long the cache waits for the controller to write the
// token key; past it the container exits and the kubelet restarts it.
const keyWait = 5 * time.Minute

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file (only its cache section is used)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	setupLogging(cfg.Log.Level)
	slog.Info("starting drawbar cache", "version", version.Full())

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := run(ctx, cfg.Cache); err != nil {
		slog.Error("fatal error", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.CacheConfig) error {
	if !cfg.Enabled {
		return errors.New("cache.enabled is false")
	}
	if cfg.Dir == "" || cfg.AuthDir == "" {
		return errors.New("cache.dir and cache.auth_dir are required")
	}
	keyCtx, cancelKey := context.WithTimeout(ctx, keyWait)
	defer cancelKey()
	key, err := cache.WaitForKey(keyCtx, cfg.KeyFile())
	if err != nil {
		return err
	}
	h, err := cache.StartHandlerAuth(cfg.Dir, cfg.ServiceName, cfg.Port,
		cache.Auth{Key: key, RevokeDir: cfg.RevokeDir()})
	if err != nil {
		return fmt.Errorf("starting cache server: %w", err)
	}
	h.SetMaxJobBytes(cfg.MaxJobBytes)
	h.SetMinFreeBytes(cfg.MinFreeBytes)
	slog.Info("cache server started", "url", h.ExternalURL(), "dir", cfg.Dir,
		"max_job_bytes", cfg.MaxJobBytes, "min_free_bytes", cfg.MinFreeBytes)

	<-ctx.Done()
	slog.Info("cache server stopping")
	return h.Close()
}

func setupLogging(level string) {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l})))
}
