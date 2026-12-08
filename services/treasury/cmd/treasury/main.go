// Command treasury serves treasury.v1.TreasuryService, runs the Transfer and Sweep Temporal worker (and Ramp, when the
// local mock ramp provider is configured) and the block scanner, all in the same process.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	gootel "go.opentelemetry.io/otel"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/mtls"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/config"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/metrics"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/scanner"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

const (
	telemetryFlushGrace = 10 * time.Second
	startupCallTimeout  = 30 * time.Second
	scanEvery           = time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("treasury stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	signerTLS, err := mtls.ClientConfig(cfg.SignerTLS.Cert, cfg.SignerTLS.Key, cfg.SignerTLS.CA)
	if err != nil {
		return err
	}
	shutdownTelemetry, err := otel.Setup(ctx, "treasury")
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
	// The signer is the one mTLS link (ADR 0083); ledger, pour and recon stay plaintext inside the private network.
	signerConn, err := grpc.NewClient(cfg.SignerTarget, grpc.WithTransportCredentials(credentials.NewTLS(signerTLS)), grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		return fmt.Errorf("dial signer %s: %w", cfg.SignerTarget, err)
	}
	defer func() { _ = signerConn.Close() }()
	signer := signerv1.NewSignerServiceClient(signerConn)
	ledgerConn, err := grpc.NewClient(cfg.LedgerTarget, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		return fmt.Errorf("dial ledger %s: %w", cfg.LedgerTarget, err)
	}
	defer func() { _ = ledgerConn.Close() }()
	ledger := ledgerv1.NewLedgerServiceClient(ledgerConn)
	eth, err := ethclient.DialContext(ctx, cfg.ChainRPCURL)
	if err != nil {
		// Not wrapped: a malformed URL's error repeats the URL, which may carry a provider key.
		return errors.New("chain rpc: cannot dial DRIZZLE_CHAIN_RPC_URL")
	}
	defer eth.Close()

	callCtx, cancel := context.WithTimeout(ctx, startupCallTimeout)
	defer cancel()
	evm := chain.NewEVM(eth, cfg.USDC)
	if err := chain.CheckTokenDomain(callCtx, evm, cfg.TokenName, cfg.TokenVersion); err != nil {
		return err
	}
	key, err := signer.CreateKey(callCtx, &signerv1.CreateKeyRequest{Label: transfer.KeyLabel, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_TREASURY})
	if err != nil {
		return fmt.Errorf("signer CreateKey %q: %w", transfer.KeyLabel, err)
	}
	treasury := common.HexToAddress(key.GetKey().GetAddress())

	clk := clock.System()
	w := worker.New(tc, transfer.TaskQueue, worker.Options{})
	w.RegisterWorkflow(transfer.Transfer)
	w.RegisterWorkflow(transfer.Resolve)
	acts := &transfer.Activities{
		Pool: pool, Chain: evm, Signer: signer, Clock: clk, ChainID: cfg.ChainID,
		Confirmations: cfg.Confirmations, StuckAfter: cfg.StuckAfter, ConfirmTimeout: cfg.ConfirmTimeout, MaxAttempts: cfg.MaxAttempts,
	}
	if cfg.CrashPoint == config.CrashAfterSubmit {
		slog.Warn("treasury: crash point set, the first settlement send exits the process", "crash_point", cfg.CrashPoint, "marker", cfg.CrashMarker)
		acts.AfterSend = crashOnce(cfg.CrashMarker, os.Exit)
	}
	meter := gootel.Meter("services/treasury")
	if acts.OnUnverified, err = metrics.RegisterUnverified(meter); err != nil {
		return err
	}
	if err := metrics.RegisterBalances(meter, evm, eth, treasury); err != nil {
		return err
	}
	w.RegisterActivity(acts)
	w.RegisterWorkflow(sweep.Sweep)
	w.RegisterActivity(&sweep.Activities{
		Pool: pool, Chain: evm, Signer: signer, Ledger: ledger, Clock: clk, ChainID: cfg.ChainID,
		Treasury: treasury, Token: cfg.USDC, Confirmations: cfg.Confirmations,
	})
	rampOn := cfg.RampProvider != (common.Address{})
	if rampOn {
		if err := checkRamp(callCtx, eth, cfg.RampProvider, treasury); err != nil {
			return err
		}
		acts.Unlocked = evm
		mock, err := ramp.NewMock(cfg.ChainID, pool, evm, acts, cfg.RampProvider, cfg.USDC, treasury, clk)
		if err != nil {
			return err
		}
		w.RegisterWorkflow(ramp.Ramp)
		w.RegisterActivity(&ramp.Activities{Pool: pool, Ledger: ledger, Bank: ramp.NewBankSim(cfg.RampBankSimURL), Provider: mock, Clock: clk})
		slog.Warn("treasury: the local mock ramp provider is on", "provider", cfg.RampProvider.Hex())
	}
	if err := w.Start(); err != nil {
		return fmt.Errorf("temporal worker: %w", err)
	}
	defer w.Stop()

	scan := &scanner.Scanner{
		Pool: pool, Chain: evm, Ledger: ledger, Sweeps: tc, TaskQueue: transfer.TaskQueue, Clock: clk, ChainID: cfg.ChainID,
		Treasury: treasury, CapitalSources: cfg.CapitalSources, RampProvider: cfg.RampProvider, Confirmations: cfg.Confirmations,
	}
	scanCtx, stopScan := context.WithCancel(ctx)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scan.Run(scanCtx, scanEvery)
	}()
	// Runs before the earlier defers, so no tick is in flight when the pool and connections close.
	defer func() {
		stopScan()
		<-scanDone
	}()

	lis, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}
	srv := grpcx.NewServer()
	treasuryv1.RegisterTreasuryServiceServer(srv.Server, service.New(pool, evm, tc, service.Options{
		TaskQueue: transfer.TaskQueue, Treasury: treasury, Token: cfg.USDC, Confirmations: cfg.Confirmations,
		BufferMinor: cfg.BufferMinor, Clock: clk, Signer: signer, Ramp: rampOn,
	}))
	slog.Info("treasury listening", "addr", lis.Addr().String(), "database", cfg.PG.Database, "user", cfg.PG.User,
		"temporal", cfg.TemporalTarget, "signer", cfg.SignerTarget, "ledger", cfg.LedgerTarget, "chain_id", cfg.ChainID, "treasury", treasury.Hex())
	return srv.Serve(ctx, lis)
}

// chainIDReader is what checkRamp reads from the node; ethclient.Client satisfies it.
type chainIDReader interface {
	ChainID(ctx context.Context) (*big.Int, error)
}

// checkRamp refuses the mock ramp provider unless the node itself reports Anvil's chain, and when it is the treasury
// key's address.
func checkRamp(ctx context.Context, node chainIDReader, provider, treasury common.Address) error {
	id, err := node.ChainID(ctx)
	if err != nil {
		return errors.New("chain rpc: cannot read eth_chainId")
	}
	if !id.IsUint64() || id.Uint64() != chain.LocalChainID {
		return fmt.Errorf("the mock ramp provider runs on chain %d only; the node reports %s", chain.LocalChainID, id)
	}
	if provider == treasury {
		return errors.New("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS must not be the treasury address")
	}
	return nil
}

// crashOnce is the chaos test's after_submit hook: unless marker exists, it creates it and exits with code 3, so a
// restarted process with the same configuration runs on. A marker that cannot be written means no crash, never a loop.
func crashOnce(marker string, exit func(int)) func(string) {
	return func(intentKey string) {
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // a path the operator set for the test
		if err != nil {
			return
		}
		_, _ = f.WriteString(intentKey + "\n")
		_ = f.Close()
		slog.Error("treasury: crash point after_submit, exiting", "intent_key", intentKey)
		exit(3)
	}
}
