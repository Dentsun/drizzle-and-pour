// Command accounts-api serves the public REST API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/server"
)

const (
	shutdownGrace = 10 * time.Second
	// closingInterval is how often the job that finishes closing sub-accounts runs (ADR 0043).
	closingInterval = time.Minute
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("accounts-api stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "accounts-api")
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

	// Plaintext gRPC: the ledger and treasury are on the same host or network in v1. Both clients connect lazily, so
	// treasury need not be up for accounts-api to start.
	conn, err := grpc.NewClient(cfg.LedgerTarget, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		return fmt.Errorf("ledger client %s: %w", cfg.LedgerTarget, err)
	}
	defer func() { _ = conn.Close() }()
	treasuryConn, err := grpc.NewClient(cfg.TreasuryTarget, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		return fmt.Errorf("treasury client %s: %w", cfg.TreasuryTarget, err)
	}
	defer func() { _ = treasuryConn.Close() }()

	srv, err := server.New(pool, ledgerv1.NewLedgerServiceClient(conn), treasuryv1.NewTreasuryServiceClient(treasuryConn),
		cfg.JWTKey, cfg.PANKey, cfg.BankWebhookSecret, clock.System())
	if err != nil {
		return err
	}
	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(func(ctx context.Context) error { return pg.Healthy(ctx, pool) }),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	closingCtx, stopClosing := context.WithCancel(ctx)
	closingDone := make(chan struct{})
	go func() {
		defer close(closingDone)
		srv.RunClosing(closingCtx, closingInterval)
	}()
	// Waited for before the deferred pool and ledger closes run: a pass may sit between a ledger posting and its commit.
	defer func() {
		stopClosing()
		<-closingDone
	}()
	go func() {
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
		defer cancel()
		if err := httpSrv.Shutdown(grace); err != nil {
			slog.Error("accounts-api shutdown", "err", err)
		}
	}()
	slog.Info("accounts-api listening", "addr", lis.Addr().String(), "database", cfg.PG.Database, "user", cfg.PG.User, "ledger", cfg.LedgerTarget, "treasury", cfg.TreasuryTarget)
	if err := httpSrv.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
