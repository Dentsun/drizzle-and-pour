// Command pour serves pour.v1.PourService and runs the DailyClose Temporal worker in the same process.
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
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/metrics"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/service"
)

const (
	telemetryFlushGrace = 10 * time.Second
	fetchTimeout        = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("pour stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "pour")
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

	tc, err := client.Dial(client.Options{HostPort: cfg.TemporalTarget, Namespace: "default", Logger: log.NewStructuredLogger(slog.Default())})
	if err != nil {
		return fmt.Errorf("temporal %s: %w", cfg.TemporalTarget, err)
	}
	defer tc.Close()
	// No readiness wait: an activity that cannot reach the ledger, policy, treasury or recon retries.
	ledgerConn, err := dial(cfg.LedgerTarget)
	if err != nil {
		return err
	}
	defer func() { _ = ledgerConn.Close() }()
	policyConn, err := dial(cfg.PolicyTarget)
	if err != nil {
		return err
	}
	defer func() { _ = policyConn.Close() }()
	treasuryConn, err := dial(cfg.TreasuryTarget)
	if err != nil {
		return err
	}
	defer func() { _ = treasuryConn.Close() }()
	reconConn, err := dial(cfg.ReconTarget, cfg.OpsAuth.DialOption())
	if err != nil {
		return err
	}
	defer func() { _ = reconConn.Close() }()
	clk := clock.System()
	if err := metrics.Register(gootel.Meter("services/pour"), metrics.NewStore(pool), clk); err != nil {
		return err
	}
	w := worker.New(tc, dayclose.TaskQueue, worker.Options{})
	w.RegisterWorkflow(dayclose.DailyClose)
	w.RegisterWorkflow(dayclose.ScheduledClose)
	w.RegisterWorkflow(dayclose.CloseNow)
	acts := &dayclose.Activities{
		Pool: pool, HTTP: &http.Client{Timeout: fetchTimeout}, NetworkSimURL: cfg.NetworkSimURL, PANKey: cfg.PANKey, Clock: clk,
		Ledger: ledgerv1.NewLedgerServiceClient(ledgerConn), Policy: policyv1.NewPolicyServiceClient(policyConn),
		Treasury: treasuryv1.NewTreasuryServiceClient(treasuryConn), Recon: reconv1.NewReconServiceClient(reconConn),
		NetworkConfirmTimeout: cfg.NetworkConfirmTimeout,
	}
	if cfg.CrashPoint == config.CrashMidClearingFile {
		slog.Warn("pour: crash point set, the first clearing file posted exits the process midway", "crash_point", cfg.CrashPoint, "marker", cfg.CrashMarker, "crash_after", cfg.CrashAfter)
		acts.Crash, acts.CrashAfter = crashpoint.Once(cfg.CrashPoint, cfg.CrashMarker, os.Exit), cfg.CrashAfter
	}
	w.RegisterActivity(acts)
	if err := w.Start(); err != nil {
		return fmt.Errorf("temporal worker: %w", err)
	}
	defer w.Stop()
	if err := dayclose.EnsureSchedule(ctx, tc.ScheduleClient(), cfg.CloseSchedule); err != nil {
		return fmt.Errorf("daily-close schedule: %w", err)
	}

	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	srv := grpcx.NewServer(cfg.OpsAuth.ServerOptions()...)
	pourv1.RegisterPourServiceServer(srv.Server, service.New(pool, tc, dayclose.TaskQueue, clk, treasuryv1.NewTreasuryServiceClient(treasuryConn)))
	go prune.Daily(ctx, pool, clk, prune.Outbox(cfg.PruneOutboxAfter))
	slog.Info("pour listening", "addr", lis.Addr().String(), "database", cfg.PG.Database, "user", cfg.PG.User, "temporal", cfg.TemporalTarget)
	return srv.Serve(ctx, lis)
}

func dial(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(target, append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStatsHandler(otelgrpc.NewClientHandler())}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}
