// Command ledger serves ledger.v1.LedgerService.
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

	"github.com/jackc/pgx/v5/pgxpool"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/invariantjob"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

const (
	healthPollInterval   = 2 * time.Second
	metricsShutdownGrace = 5 * time.Second // lets an in-flight scrape finish
	telemetryFlushGrace  = 10 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("ledger stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Without Setup the gRPC server handler records nothing, so a tap's trace would have no ledger spans.
	shutdownTelemetry, err := otel.Setup(ctx, "ledger")
	if err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), telemetryFlushGrace)
		defer cancel()
		_ = shutdownTelemetry(flush)
	}()
	pool, err := pg.NewPool(ctx, cfg.PG)
	if err != nil {
		return err
	}
	defer pool.Close()

	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	srv := grpcx.NewServer()
	ledger := service.New(pool)
	if cfg.CrashPoint == config.CrashAfterCommitBeforeReply {
		slog.Warn("ledger: crash point set, the first hold placed exits the process before its reply", "crash_point", cfg.CrashPoint, "marker", cfg.CrashMarker)
		ledger.AfterPlaceHold = crashpoint.Once(cfg.CrashPoint, cfg.CrashMarker, os.Exit)
	}
	ledgerv1.RegisterLedgerServiceServer(srv.Server, ledger)

	// NOT_SERVING until Postgres answers, and again whenever it stops answering.
	srv.SetServing(ledgerv1.LedgerService_ServiceDesc.ServiceName, false)
	go reportHealth(ctx, srv, pool)

	jobCtx, stopJob := context.WithCancel(ctx)
	defer stopJob()
	job := invariantjob.New(pool, cfg.InvariantInterval)
	go job.Run(jobCtx)
	go serveMetrics(jobCtx, cfg.MetricsAddr, job)
	go prune.Daily(jobCtx, pool, clock.System(), prune.Outbox(cfg.PruneOutboxAfter))

	slog.Info("ledger listening", "addr", lis.Addr().String(), "database", cfg.PG.Database, "user", cfg.PG.User)
	return srv.Serve(ctx, lis)
}

func reportHealth(ctx context.Context, srv *grpcx.Server, pool *pgxpool.Pool) {
	for {
		srv.SetServing(ledgerv1.LedgerService_ServiceDesc.ServiceName, pg.Healthy(ctx, pool) == nil)
		select {
		case <-ctx.Done():
			return
		case <-time.After(healthPollInterval):
		}
	}
}

// serveMetrics exposes the invariant job's metrics. A failure here is logged, not fatal: the ledger's own job is to serve money calls.
func serveMetrics(ctx context.Context, addr string, h http.Handler) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", h)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), metricsShutdownGrace)
		defer cancel()
		if err := srv.Shutdown(grace); err != nil {
			slog.Error("ledger metrics server shutdown", "addr", addr, "err", err)
		}
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("ledger metrics server stopped", "addr", addr, "err", err)
	}
}
