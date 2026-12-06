// Command network-sim plays the merchant and the card network for Drizzle's own tests and demos: it sends ISO 8583
// authorizations and reversals to card-auth and serves a small HTTP control API to drive them.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/api"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/config"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

const (
	shutdownGrace = 10 * time.Second
	// issuerWait is how long start-up retries the connection to card-auth, so the two can be started in any order.
	issuerWait = 30 * time.Second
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
	pool, err := pg.NewPool(ctx, cfg.PG)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pg.Healthy(ctx, pool); err != nil {
		return err
	}
	issuer, err := dialIssuer(ctx, cfg.CardAuthAddr)
	if err != nil {
		return err
	}
	defer func() { _ = issuer.Close() }()

	clk := clock.System()
	s, err := sim.New(pool, clk, issuer, sim.Options{AcquirerID: cfg.AcquirerID, ReplyTimeout: cfg.ReplyTimeout})
	if err != nil {
		return err
	}
	if cfg.DevMerchantKeys {
		slog.Warn("network-sim: DRIZZLE_NETWORK_SIM_MERCHANT_KEYS is unset, so the public development merchant key is valid; never expose this simulator")
	}
	if err := sim.SetMerchantKeys(ctx, pool, cfg.MerchantKeys); err != nil {
		return err
	}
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

// dialIssuer connects to card-auth, retrying for issuerWait. shortcut: the connection is not redialled once it is up,
// so a card-auth restart needs a network-sim restart too; add a reconnecting Issuer when a scenario needs it.
func dialIssuer(ctx context.Context, addr string) (*iso8583.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, issuerWait)
	defer cancel()
	for {
		c, err := iso8583.Dial(ctx, addr, func(err error) { slog.Warn("network-sim: issuer connection", "err", err) })
		if err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("card-auth %s: %w", addr, errors.Join(err, ctx.Err()))
		case <-time.After(time.Second):
		}
	}
}
