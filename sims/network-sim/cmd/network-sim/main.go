// Command network-sim plays the merchant and the card network for Drizzle's own tests and demos: it sends ISO 8583
// authorizations and reversals to card-auth and serves a small HTTP control API to drive them.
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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/api"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/config"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/watcher"
)

const (
	shutdownGrace = 10 * time.Second
	// settlementPoll is shorter than two Anvil blocks and far under a public chain's, so a payment is noticed within a block or two of its tenth confirmation.
	settlementPoll = 2 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("network-sim stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "network-sim")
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
	issuer := iso8583.NewRedialer(cfg.CardAuthAddr, func(err error) { slog.Warn("network-sim: issuer connection", "err", err) })
	defer func() { _ = issuer.Close() }()

	clk := clock.System()
	s, err := sim.New(pool, clk, issuer, sim.Options{
		AcquirerID: cfg.AcquirerID, ReplyTimeout: cfg.ReplyTimeout, Interchange: cfg.Interchange, ChainID: cfg.ChainID, SettlementAddress: cfg.SettlementAddress,
	})
	if err != nil {
		return err
	}
	if cfg.DevMerchantKeys {
		slog.Warn("network-sim: DRIZZLE_NETWORK_SIM_MERCHANT_KEYS is unset, so the public development merchant key is valid; never expose this simulator")
	}
	if err := sim.SetMerchantKeys(ctx, pool, cfg.MerchantKeys); err != nil {
		return err
	}
	if err := sim.SetMerchantOrigins(ctx, pool, cfg.MerchantOrigins); err != nil {
		return err
	}
	// Dialing over HTTP connects on the first call, so the chain can come up after network-sim.
	chain, err := ethclient.DialContext(ctx, cfg.RPCURL)
	if err != nil {
		return err
	}
	defer chain.Close()
	go watcher.New(pool, chain, common.HexToAddress(cfg.TokenAddress), common.HexToAddress(cfg.SettlementAddress), clk).Run(ctx, settlementPoll)
	handler := api.New(s, pool, clk)
	go handler.RunSweep(ctx, time.Minute)
	srv := &http.Server{Addr: cfg.Addr, Handler: handler.Routes(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("network-sim listening", "addr", cfg.Addr, "card_auth", cfg.CardAuthAddr, "database", cfg.PG.Database, "user", cfg.PG.User)

	select {
	case err := <-failed:
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	case <-ctx.Done():
	}
	slog.Info("network-sim shutting down")
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	return srv.Shutdown(drain)
}
