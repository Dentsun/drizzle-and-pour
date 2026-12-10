// Command dashboard serves the bare-bones web pages for a Drizzle customer: sign up, log in, the account, its sub-accounts and
// its holds and postings. It reads accounts-api and sends Add funds to bank-sim. The operator's ops view under /ops reads
// the ledger, pour and recon over gRPC, and a payment's payouts from network-sim over HTTP.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/web"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
)

const (
	defaultAddr          = "127.0.0.1:8092"
	defaultAccountsURL   = "http://127.0.0.1:8090"
	defaultBankSimURL    = "http://127.0.0.1:9161"
	defaultNetworkSimURL = "http://127.0.0.1:8091"
	defaultLedgerTarget  = "127.0.0.1:9101"
	defaultPourTarget    = "127.0.0.1:9121"
	defaultReconTarget   = "127.0.0.1:9151"
	shutdownGrace        = 10 * time.Second
	readHeaderTimeout    = 5 * time.Second
	handlerWriteTimeout  = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("dashboard stopped", "err", err)
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func run(ctx context.Context) error {
	opsAuth, err := opsauth.FromEnv()
	if err != nil {
		return err
	}
	clients, closeOps, err := ops.Dial(env("DRIZZLE_LEDGER_TARGET", defaultLedgerTarget), env("DRIZZLE_POUR_TARGET", defaultPourTarget),
		env("DRIZZLE_RECON_TARGET", defaultReconTarget), opsAuth.DialOption())
	if err != nil {
		return err
	}
	defer func() { _ = closeOps() }()
	if clients.Network, err = ops.NewNetworkSim(env("DRIZZLE_DASHBOARD_NETWORK_SIM_URL", defaultNetworkSimURL)); err != nil {
		return err
	}
	h, err := web.New(web.Deps{
		AccountsURL: env("DRIZZLE_ACCOUNTS_URL", defaultAccountsURL), BankSimURL: env("DRIZZLE_DASHBOARD_BANK_SIM_URL", defaultBankSimURL),
		Ops: &clients, OpsAuth: os.Getenv("DRIZZLE_DASHBOARD_OPS_AUTH"), ExplorerURL: os.Getenv("DRIZZLE_DASHBOARD_EXPLORER_URL"),
	})
	if err != nil {
		return err
	}
	if os.Getenv("DRIZZLE_DASHBOARD_OPS_AUTH") == "" {
		slog.Warn("dashboard: DRIZZLE_DASHBOARD_OPS_AUTH is empty, so the ops pages under /ops are open; set it anywhere but a local machine")
	}
	srv := &http.Server{
		Addr:              env("DRIZZLE_DASHBOARD_ADDR", defaultAddr),
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      handlerWriteTimeout,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("dashboard listening", "addr", srv.Addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
