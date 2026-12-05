// Command ledger serves ledger.v1.LedgerService.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

const healthPollInterval = 2 * time.Second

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
	ledgerv1.RegisterLedgerServiceServer(srv.Server, service.New(pool))

	// NOT_SERVING until Postgres answers, and again whenever it stops answering.
	srv.SetServing(ledgerv1.LedgerService_ServiceDesc.ServiceName, false)
	go reportHealth(ctx, srv, pool)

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
