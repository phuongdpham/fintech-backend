package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/config"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/infrastructure/mockswitch"
)

func main() {
	cfg, err := config.Load(config.LoadOptions{ServiceEnvFile: "apps/gateway-svc/.env"})
	if err != nil {
		slog.Error("failed to load config", slog.Any("err", err))
		os.Exit(1)
	}

	mode, err := mockswitch.ParseFaultMode(cfg.Switch.MockMode)
	if err != nil {
		slog.Error("invalid MOCK_SWITCH_MODE", slog.Any("err", err))
		os.Exit(1)
	}

	sw := mockswitch.New(mode, cfg.Switch.TimeoutDelay)
	srv := &http.Server{
		Addr:              cfg.Switch.MockAddr,
		Handler:           sw.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("mockswitch listening",
			slog.String("addr", cfg.Switch.MockAddr),
			slog.String("default_mode", string(mode)),
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("mockswitch server failed", slog.Any("err", err))
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down mockswitch")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
