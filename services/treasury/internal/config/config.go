// Package config reads treasury's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
)

// Config is treasury's runtime configuration. A malformed value is an error, never a silent default.
type Config struct {
	// PG connects as the treasury_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_TREASURY_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_TREASURY_ADDR, default 127.0.0.1:9131).
	Addr string
	// TemporalTarget is the Temporal frontend (DRIZZLE_TEMPORAL_TARGET, default localhost:7233).
	TemporalTarget string
	// SignerTarget is the signer's gRPC address (DRIZZLE_SIGNER_TARGET, default localhost:9141).
	SignerTarget string
	// SignerTLS is the client side of the signer link, the one mTLS link; there is no plaintext mode (ADR 0083).
	SignerTLS SignerTLS
	// ChainID is the chain transactions are signed for (DRIZZLE_CHAIN_ID, default 31337, Anvil).
	ChainID uint64
	// ChainRPCURL is the chain's JSON-RPC endpoint (DRIZZLE_CHAIN_RPC_URL, default http://127.0.0.1:8545). It may carry
	// a provider key, so it is never logged.
	ChainRPCURL string
	// USDC is the token contract (DRIZZLE_USDC_ADDRESS, default the first deployment from Anvil's first account).
	USDC common.Address
	// Confirmations is how many blocks make a transfer final (DRIZZLE_TREASURY_CONFIRMATIONS, default 10, at least 1).
	Confirmations int
	// StuckAfter is how long a sent transaction may go without a receipt before it is signed again with higher fees
	// (DRIZZLE_TREASURY_STUCK_AFTER, a Go duration, default 2m).
	StuckAfter time.Duration
	// ConfirmTimeout is how long a transfer may go without confirmation, counted from its first send, before it ends
	// unverified (DRIZZLE_TREASURY_CONFIRM_TIMEOUT, a Go duration, default 30m).
	ConfirmTimeout time.Duration
	// MaxAttempts is how many attempts a transfer may sign; a stuck last attempt ends it unverified
	// (DRIZZLE_TREASURY_MAX_ATTEMPTS, default 5, at least 1).
	MaxAttempts int
	// BufferMinor is the cents EnsureLiquidity wants on top of the net (DRIZZLE_TREASURY_BUFFER_MINOR, default 5000).
	BufferMinor int64
	// LedgerTarget is the ledger's gRPC address, for posting deposits and sweeps (DRIZZLE_LEDGER_TARGET, default
	// localhost:9101).
	LedgerTarget string
	// CapitalSources are the senders whose transfers to treasury are posted as capital
	// (DRIZZLE_TREASURY_CAPITAL_SOURCES, comma-separated addresses, default the zero address, so a mint is capital).
	// Setting it replaces the default.
	CapitalSources []common.Address
	// TokenName and TokenVersion are the token's EIP-712 domain; treasury refuses to start when the token reports others
	// (DRIZZLE_TREASURY_EIP712_NAME and _VERSION, default USDC and 2).
	TokenName, TokenVersion string
	// CrashPoint is a test hook for the chaos test (DRIZZLE_TREASURY_CRASH_POINT): empty is off, after_submit exits the
	// process once, right after a settlement transaction is sent and before it is recorded. CrashMarker
	// (DRIZZLE_TREASURY_CRASH_MARKER, required with it) is the file whose existence stops it firing again.
	CrashPoint, CrashMarker string
	// RampProvider is the local mock ramp provider, an account Anvil holds unlocked
	// (DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS, default empty: the ramp is off). It is refused on any chain but Anvil's
	// and when it is also a capital source.
	RampProvider common.Address
	// RampBankSimURL is bank-sim's base URL, debited for each Ramp order (DRIZZLE_TREASURY_RAMP_BANK_SIM_URL, default
	// http://127.0.0.1:9161).
	RampBankSimURL string
	// PruneOutboxAfter is how long outbox rows are kept before the daily prune deletes them
	// (DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER, a Go duration, default 168h).
	PruneOutboxAfter time.Duration
}

// SignerTLS names treasury's client certificate and key (DRIZZLE_TREASURY_TLS_CERT and _KEY) and the CA the signer's
// certificate must chain to (DRIZZLE_TREASURY_TLS_CA), PEM file paths, all required.
type SignerTLS struct {
	Cert, Key, CA string
}

// CrashAfterSubmit is the one known CrashPoint.
const CrashAfterSubmit = "after_submit"

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_TREASURY_PG_USER", "treasury_app")
	pgCfg.Password = env("DRIZZLE_TREASURY_PG_PASSWORD", "treasury_app")
	pgCfg.Database = env("DRIZZLE_TREASURY_PG_DATABASE", "treasury")
	cfg := Config{
		PG:             pgCfg,
		Addr:           env("DRIZZLE_TREASURY_ADDR", "127.0.0.1:9131"),
		TemporalTarget: env("DRIZZLE_TEMPORAL_TARGET", "localhost:7233"),
		SignerTarget:   env("DRIZZLE_SIGNER_TARGET", "localhost:9141"),
		ChainRPCURL:    env("DRIZZLE_CHAIN_RPC_URL", "http://127.0.0.1:8545"),
		LedgerTarget:   env("DRIZZLE_LEDGER_TARGET", "localhost:9101"),
		TokenName:      env("DRIZZLE_TREASURY_EIP712_NAME", "USDC"),
		TokenVersion:   env("DRIZZLE_TREASURY_EIP712_VERSION", "2"),
		SignerTLS: SignerTLS{
			Cert: os.Getenv("DRIZZLE_TREASURY_TLS_CERT"), Key: os.Getenv("DRIZZLE_TREASURY_TLS_KEY"), CA: os.Getenv("DRIZZLE_TREASURY_TLS_CA"),
		},
	}
	if cfg.SignerTLS.Cert == "" || cfg.SignerTLS.Key == "" || cfg.SignerTLS.CA == "" {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_TLS_CERT, _KEY and _CA are required for the signer link (make certs)")
	}
	if cfg.ChainID, err = strconv.ParseUint(env("DRIZZLE_CHAIN_ID", "31337"), 10, 64); err != nil || cfg.ChainID == 0 {
		return Config{}, fmt.Errorf("DRIZZLE_CHAIN_ID must be a positive integer")
	}
	token := env("DRIZZLE_USDC_ADDRESS", "0x5FbDB2315678afecb367f032d93F642f64180aa3")
	if !common.IsHexAddress(token) {
		return Config{}, fmt.Errorf("DRIZZLE_USDC_ADDRESS %q is not a hex address", token)
	}
	cfg.USDC = common.HexToAddress(token)
	if cfg.Confirmations, err = strconv.Atoi(env("DRIZZLE_TREASURY_CONFIRMATIONS", "10")); err != nil || cfg.Confirmations < 1 {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_CONFIRMATIONS must be an integer of at least 1")
	}
	if cfg.StuckAfter, err = time.ParseDuration(env("DRIZZLE_TREASURY_STUCK_AFTER", "2m")); err != nil || cfg.StuckAfter <= 0 {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_STUCK_AFTER must be a positive Go duration, like 2m")
	}
	if cfg.ConfirmTimeout, err = time.ParseDuration(env("DRIZZLE_TREASURY_CONFIRM_TIMEOUT", "30m")); err != nil || cfg.ConfirmTimeout <= 0 {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_CONFIRM_TIMEOUT must be a positive Go duration, like 30m")
	}
	if cfg.MaxAttempts, err = strconv.Atoi(env("DRIZZLE_TREASURY_MAX_ATTEMPTS", "5")); err != nil || cfg.MaxAttempts < 1 {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_MAX_ATTEMPTS must be an integer of at least 1")
	}
	if cfg.BufferMinor, err = strconv.ParseInt(env("DRIZZLE_TREASURY_BUFFER_MINOR", "5000"), 10, 64); err != nil || cfg.BufferMinor < 0 {
		return Config{}, fmt.Errorf("DRIZZLE_TREASURY_BUFFER_MINOR must be an integer of at least 0")
	}
	for _, a := range strings.Split(env("DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x0000000000000000000000000000000000000000"), ",") {
		a = strings.TrimSpace(a)
		if !common.IsHexAddress(a) {
			return Config{}, fmt.Errorf("DRIZZLE_TREASURY_CAPITAL_SOURCES: %q is not a hex address", a)
		}
		cfg.CapitalSources = append(cfg.CapitalSources, common.HexToAddress(a))
	}
	if cfg.PruneOutboxAfter, err = prune.After("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER", prune.OutboxAfter); err != nil {
		return Config{}, err
	}
	if cfg.CrashPoint, cfg.CrashMarker, err = crashpoint.Load("DRIZZLE_TREASURY", CrashAfterSubmit); err != nil {
		return Config{}, err
	}
	cfg.RampBankSimURL = env("DRIZZLE_TREASURY_RAMP_BANK_SIM_URL", "http://127.0.0.1:9161")
	if p := os.Getenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS"); p != "" {
		if !common.IsHexAddress(p) {
			return Config{}, fmt.Errorf("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS %q is not a hex address", p)
		}
		cfg.RampProvider = common.HexToAddress(p)
		switch {
		case cfg.ChainID != chain.LocalChainID:
			return Config{}, fmt.Errorf("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS is the local mock provider: set it only on chain %d, not %d", chain.LocalChainID, cfg.ChainID)
		case slices.Contains(cfg.CapitalSources, cfg.RampProvider):
			return Config{}, fmt.Errorf("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS must not be a capital source: its transfers are ramps, never capital")
		}
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
