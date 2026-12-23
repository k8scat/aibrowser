package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/k8scat/aibrowser/manager/internal/config"
	"github.com/k8scat/aibrowser/manager/internal/driver"
	"github.com/k8scat/aibrowser/manager/internal/httpapi"
	"github.com/k8scat/aibrowser/manager/internal/service"
	"github.com/k8scat/aibrowser/manager/internal/store"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, logger); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("aibrowser-manager stopped with error", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.DataDir, cfg.AdoptLegacy, logger)
	if err != nil {
		return fmt.Errorf("初始化存储失败: %w", err)
	}

	var drv driver.Driver
	switch cfg.Driver {
	case "docker":
		drv = driver.NewDockerDriver(cfg)
	case "kubernetes":
		drv, err = driver.NewK8sDriver(cfg)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("未知驱动: %s", cfg.Driver)
	}

	mgr := service.New(st, drv, cfg.MaxInstances, logger)
	if err := mgr.Reconcile(ctx); err != nil {
		logger.Warn("启动对账未完全成功", "error", err)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           httpapi.NewServer(mgr, cfg.APIToken),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("aibrowser-manager listening", "addr", cfg.ListenAddr, "driver", cfg.Driver, "data_dir", cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}
