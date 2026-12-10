// Command card-auth serves the ISO 8583 endpoint: it answers 0100, 0400 and 0800 messages, and publishes the decisions
// as events through its outbox.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/service"
)

const (
	shutdownGrace = 10 * time.Second
	// drainTimeout is how long shutdown waits for messages in flight before it closes their connections.
	drainTimeout = 5 * time.Second
	// readyTimeout is how long start-up waits for the policy and ledger connections, so the first tap does not pay
	// for connecting.
	readyTimeout = 30 * time.Second
	// replyFlush is the time the server gets to write the last replies after the drain.
	replyFlush = 200 * time.Millisecond
	// markPoolConns sizes the pool kept for the void mark, all of it connected ahead because the mark budget (250 ms by
	// default, ADR 0123) is too short to dial reliably. Its only job is that a burst on the main pool cannot make a 91
	// wait for a connection.
	markPoolConns = 4
)

// markPoolConfig is the main pool's config with the changes the void mark needs (ADR 0123). The pool is full and kept
// idle, so a mark rarely dials; and it is never pinged on acquire, because the ping is an extra round trip inside the
// mark's budget for every connection idle over a second. A dead connection fails the mark once and is replaced.
func markPoolConfig(c *pgxpool.Config) *pgxpool.Config {
	c.MinConns, c.MaxConns, c.MinIdleConns = markPoolConns, markPoolConns, markPoolConns
	c.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	return c
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("card-auth stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "card-auth")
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
	markCfg := markPoolConfig(pool.Config())
	markPool, err := pgxpool.NewWithConfig(ctx, markCfg)
	if err != nil {
		return fmt.Errorf("mark pool: %w", err)
	}
	defer markPool.Close()
	if err := pg.Healthy(ctx, markPool); err != nil {
		return err
	}

	policyConn, err := dial(ctx, cfg.PolicyTarget)
	if err != nil {
		return fmt.Errorf("policy %s: %w", cfg.PolicyTarget, err)
	}
	defer func() { _ = policyConn.Close() }()
	ledgerConn, err := dial(ctx, cfg.LedgerTarget)
	if err != nil {
		return fmt.Errorf("ledger %s: %w", cfg.LedgerTarget, err)
	}
	defer func() { _ = ledgerConn.Close() }()

	clk := clock.System()
	handler, err := service.New(pool, markPool, clk, policyv1.NewPolicyServiceClient(policyConn), ledgerv1.NewLedgerServiceClient(ledgerConn), service.Options{
		PANKey: cfg.PANKey, Deadline: cfg.Deadline, PolicyBudget: cfg.PolicyBudget, LedgerBudget: cfg.LedgerBudget, VoidInterval: cfg.VoidInterval, MarkBudget: cfg.MarkBudget,
		CardQueueDepth: cfg.CardQueueDepth,
	})
	if err != nil {
		return err
	}
	srv := iso8583.NewServer(handler.Handle, func(err error) { slog.Warn("card-auth: connection error", "err", err) })
	if err := srv.Start(cfg.Addr); err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	slog.Info("card-auth listening", "addr", srv.Addr(), "database", cfg.PG.Database, "user", cfg.PG.User)

	loopCtx, stopLoop := context.WithCancel(context.WithoutCancel(ctx))
	var loop sync.WaitGroup
	loop.Add(1)
	go func() { defer loop.Done(); handler.RunVoidLoop(loopCtx) }()
	go prune.Daily(ctx, pool, clk, prune.Outbox(cfg.PruneOutboxAfter))

	<-ctx.Done()
	slog.Info("card-auth shutting down")
	// Drain first: a handler that loses its connection mid-way leaves a hold behind that only the void loop clears.
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	if err := handler.Shutdown(drain); err != nil {
		slog.Warn("card-auth: drain cut short, the void loop will clear what is left", "err", err)
	}
	// shortcut: platform/iso8583 has no write-complete hook, so a fixed pause lets the last replies out; replace it with a hook if the platform adds one.
	time.Sleep(replyFlush)
	srv.Close()
	stopLoop()
	loop.Wait()
	return nil
}

// dial connects to a gRPC target and waits for the connection to be READY before it returns.
func dial(ctx context.Context, target string) (*grpc.ClientConn, error) {
	// Plaintext gRPC: policy and the ledger are on the same host or network in v1.
	// WithIdleTimeout(0) keeps the channel connected, so the first tap after a pause does not reconnect inside the deadline.
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()), grpc.WithIdleTimeout(0))
	if err != nil {
		return nil, err
	}
	ready, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	conn.Connect()
	for state := conn.GetState(); state != connectivity.Ready; state = conn.GetState() {
		if !conn.WaitForStateChange(ready, state) {
			_ = conn.Close()
			return nil, fmt.Errorf("not ready after %s: %w", readyTimeout, ready.Err())
		}
	}
	return conn, nil
}
