// Command policy serves policy.v1.PolicyService and keeps the spender read model and the daily-limit reservations up to
// date from Kafka.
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
	gootel "go.opentelemetry.io/otel"

	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/service"
)

const (
	shutdownGrace      = 10 * time.Second
	healthPollInterval = 2 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("policy stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "policy")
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
	in, err := kafka.NewConsumer(cfg.Brokers, consumer.Name, consumer.Topics...)
	if err != nil {
		return err
	}
	defer in.Close()

	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	clk := clock.System()
	policy := service.New(pool, clk)
	if err := policy.RegisterStuckGauge(gootel.Meter("services/policy"), cfg.StuckAfter); err != nil {
		return err
	}
	srv := grpcx.NewServer()
	policyv1.RegisterPolicyServiceServer(srv.Server, policy)
	// NOT_SERVING until Postgres answers, and again whenever it stops answering.
	srv.SetServing(policyv1.PolicyService_ServiceDesc.ServiceName, false)

	// The server and the consumer run together; the first to stop, with or without an error, stops the other.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go reportHealth(ctx, srv, pool)
	go prune.Daily(ctx, pool, clk, prune.Inbox(cfg.PruneInboxAfter))
	slog.Info("policy listening", "addr", lis.Addr().String(), "topics", consumer.Topics, "group", consumer.Name, "database", cfg.PG.Database, "user", cfg.PG.User)
	stopped := make(chan error, 2)
	go func() { stopped <- srv.Serve(ctx, lis) }()
	go func() { stopped <- kafka.Run(ctx, in, consumer.New(pool).Handle) }()
	first := <-stopped
	cancel()
	if second := <-stopped; first == nil {
		first = second
	}
	return first
}

func reportHealth(ctx context.Context, srv *grpcx.Server, pool *pgxpool.Pool) {
	for {
		srv.SetServing(policyv1.PolicyService_ServiceDesc.ServiceName, pg.Healthy(ctx, pool) == nil)
		select {
		case <-ctx.Done():
			return
		case <-time.After(healthPollInterval):
		}
	}
}
