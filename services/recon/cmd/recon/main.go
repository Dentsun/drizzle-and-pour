// Command recon serves recon.v1.ReconService and opens exceptions from the events other services publish.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	gootel "go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/invariant"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/metrics"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/service"
)

const (
	telemetryFlushGrace = 10 * time.Second
	adviceTimeout       = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("recon stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "recon")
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
	if err := pg.Healthy(ctx, pool); err != nil {
		return err
	}
	in, err := kafka.NewConsumer(cfg.Brokers, consumer.Name, consumer.Topics...)
	if err != nil {
		return err
	}
	defer in.Close()

	// No readiness wait: a Run that cannot reach a service it reads answers Unavailable and the caller retries.
	ledgerConn, err := dial(cfg.LedgerTarget)
	if err != nil {
		return err
	}
	defer func() { _ = ledgerConn.Close() }()
	pourConn, err := dial(cfg.PourTarget, cfg.OpsAuth.DialOption())
	if err != nil {
		return err
	}
	defer func() { _ = pourConn.Close() }()
	treasuryConn, err := dial(cfg.TreasuryTarget)
	if err != nil {
		return err
	}
	defer func() { _ = treasuryConn.Close() }()
	clk := clock.System()
	ledger, treasury := ledgerv1.NewLedgerServiceClient(ledgerConn), treasuryv1.NewTreasuryServiceClient(treasuryConn)
	svc := service.New(pool, service.Deps{
		Ledger: ledger, Pour: pourv1.NewPourServiceClient(pourConn), Treasury: treasury,
		HTTP: &http.Client{Timeout: adviceTimeout}, NetworkSimURL: cfg.NetworkSimURL, BankSimURL: cfg.BankSimURL,
	}, clk)
	if cfg.BankSimURL == "" {
		slog.Warn("recon runs without the bank leg: DRIZZLE_RECON_BANK_SIM_TARGET is empty")
	}
	job := invariant.New(ledger, treasury)
	if err := job.Register(gootel.Meter("services/recon")); err != nil {
		return err
	}
	if err := metrics.Register(gootel.Meter("services/recon"), metrics.NewStore(pool), clk); err != nil {
		return err
	}
	// No health check: without the role (a volume older than its init script) recon still runs and the slot gauges
	// report nothing.
	metricsPool, err := pg.NewPool(ctx, cfg.MetricsPG)
	if err != nil {
		return err
	}
	defer metricsPool.Close()
	if err := metrics.RegisterSlots(gootel.Meter("services/recon"), metrics.NewSlotStore(metricsPool)); err != nil {
		return err
	}

	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	srv := grpcx.NewServer(cfg.OpsAuth.ServerOptions()...)
	reconv1.RegisterReconServiceServer(srv.Server, svc)

	// The server and the consumer run together; the first to stop, with or without an error, stops the other.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slog.Info("recon listening", "addr", lis.Addr().String(), "topics", consumer.Topics, "group", consumer.Name, "database", cfg.PG.Database, "user", cfg.PG.User)
	stopped := make(chan error, 2)
	go func() { stopped <- srv.Serve(ctx, lis) }()
	go func() { stopped <- kafka.Run(ctx, in, consumer.New(pool, clk).Handle) }()
	go job.Run(ctx)
	go prune.Daily(ctx, pool, clk, prune.Outbox(cfg.PruneOutboxAfter), prune.Inbox(cfg.PruneInboxAfter))
	first := <-stopped
	cancel()
	if second := <-stopped; first == nil {
		first = second
	}
	return first
}

func dial(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(target, append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStatsHandler(otelgrpc.NewClientHandler())}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}
