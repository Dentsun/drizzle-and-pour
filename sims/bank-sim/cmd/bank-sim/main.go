// Command bank-sim plays Drizzle's bank: it records ACH transfers, returns and Ramp debits in its own Postgres database,
// sends each transfer and return to accounts-api as a signed webhook until it is acknowledged, and serves the statement.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/api"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/config"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/store"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/webhook"
)

const (
	shutdownGrace = 10 * time.Second
	// deliveryPoll is how often due webhooks are sent; a new transfer's first delivery waits at most this long.
	deliveryPoll = 250 * time.Millisecond
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("bank-sim stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "bank-sim")
	if err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
		defer cancel()
		_ = shutdownTelemetry(flush)
	}()
	pool, err := pg.NewPool(ctx, cfg.PG)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pg.Healthy(ctx, pool); err != nil {
		return err
	}

	clk := clock.System()
	go webhook.New(pool, clk, cfg.WebhookURL, cfg.WebhookSecret).Run(ctx, deliveryPoll)
	srv := &http.Server{Addr: cfg.Addr, Handler: api.New(store.New(pool, clk)).Routes(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("bank-sim listening", "addr", cfg.Addr, "webhook", cfg.WebhookURL, "database", cfg.PG.Database, "user", cfg.PG.User)

	select {
	case err := <-failed:
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	case <-ctx.Done():
	}
	slog.Info("bank-sim shutting down")
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	return srv.Shutdown(drain)
}
