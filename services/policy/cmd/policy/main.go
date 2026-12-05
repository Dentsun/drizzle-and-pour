// Command policy keeps the spender read model and the daily-limit reservations up to date from Kafka.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/consumer"
)

const shutdownGrace = 10 * time.Second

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
	slog.Info("policy consuming", "topics", consumer.Topics, "group", consumer.Name, "database", cfg.PG.Database, "user", cfg.PG.User)
	return kafka.Run(ctx, in, consumer.New(pool).Handle)
}
