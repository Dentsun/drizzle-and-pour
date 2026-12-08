// Command signer serves signer.v1.SignerService over keys held in a PKCS#11 HSM. Only a build with the softhsm tag
// (cgo, the signer image) can open the HSM; any other build compiles but refuses to start.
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

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/mtls"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/service"
)

const (
	telemetryFlushGrace = 10 * time.Second
	// clientName is the one caller the signer serves: only treasury may ask for signatures.
	clientName = "treasury"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("signer stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tlsCfg, err := mtls.ServerConfig(cfg.TLS.Cert, cfg.TLS.Key, cfg.TLS.ClientCA, clientName)
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "signer")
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
	k, closeKeys, err := openKeys(cfg.HSM)
	if err != nil {
		return err
	}
	defer func() { _ = closeKeys() }()

	svc := service.New(pool, k, cfg.Policy, clock.System())
	if err := svc.SyncAllowList(ctx); err != nil {
		return fmt.Errorf("sync allow list: %w", err)
	}
	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	srv := grpcx.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	signerv1.RegisterSignerServiceServer(srv.Server, svc)
	slog.Info("signer listening", "addr", lis.Addr().String(), "database", cfg.PG.Database, "user", cfg.PG.User,
		"hsm_token", cfg.HSM.Token, "chain_id", cfg.Policy.Domain.ChainID, "token", cfg.Policy.Domain.Token, "recipients", len(cfg.Policy.Recipients))
	return srv.Serve(ctx, lis)
}
