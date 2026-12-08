// Package config reads pour's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// Config is pour's runtime configuration.
type Config struct {
	// PG connects as the pour_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_POUR_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_POUR_ADDR, default 127.0.0.1:9121).
	Addr string
	// PANKey keys the HMAC that replaces each card number of a clearing file (DRIZZLE_PAN_HMAC_KEY, required, at least
	// 32 bytes, used as they are).
	PANKey []byte
	// TemporalTarget is the Temporal frontend (DRIZZLE_TEMPORAL_TARGET, default localhost:7233).
	TemporalTarget string
	// NetworkSimURL is where the clearing files are fetched (DRIZZLE_NETWORK_SIM_URL, default http://127.0.0.1:8091).
	NetworkSimURL string
	// LedgerTarget is the ledger's gRPC address, for posting the records (DRIZZLE_LEDGER_TARGET, default localhost:9101).
	LedgerTarget string
	// PolicyTarget is policy's gRPC address, for resolving each record's card (DRIZZLE_POLICY_TARGET, default
	// localhost:9111).
	PolicyTarget string
	// TreasuryTarget is treasury's gRPC address, for the liquidity check and the settlement transfer
	// (DRIZZLE_POUR_TREASURY_TARGET, default localhost:9131).
	TreasuryTarget string
	// ReconTarget is recon's gRPC address, for the day's reconciliation (DRIZZLE_POUR_RECON_TARGET, default
	// localhost:9151).
	ReconTarget string
	// NetworkConfirmTimeout is how long the close waits for network-sim to confirm the settlement before it raises
	// network_unconfirmed and goes on (DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT, a Go duration, default 10m).
	NetworkConfirmTimeout time.Duration
	// CloseSchedule is the cron spec of the daily-close Temporal schedule (DRIZZLE_POUR_CLOSE_SCHEDULE); empty means no
	// schedule.
	CloseSchedule string
	// CrashPoint is a chaos-test hook (DRIZZLE_POUR_CRASH_POINT): empty is off, mid_clearing_file exits the process
	// once, inside a clearing file's posting, right after the ledger commits a record and before pour marks it posted.
	// CrashMarker (DRIZZLE_POUR_CRASH_MARKER, required with it) is the file whose existence stops it firing again.
	CrashPoint, CrashMarker string
	// CrashAfter is the record the crash point waits for, counted from 1 in the pending records of the posting
	// (DRIZZLE_POUR_CRASH_AFTER); 0 means half of them.
	CrashAfter int
	// OpsAuth is the basic auth pour's gRPC requires and its calls to recon send (DRIZZLE_OPS_USER, DRIZZLE_OPS_PASSWORD;
	// off when unset, unless DRIZZLE_OPS_AUTH_REQUIRED=1 makes that an error).
	OpsAuth opsauth.Config
	// PruneOutboxAfter is how long outbox rows are kept before the daily prune deletes them
	// (DRIZZLE_POUR_PRUNE_OUTBOX_AFTER, a Go duration, default 168h).
	PruneOutboxAfter time.Duration
}

// CrashMidClearingFile is the one known CrashPoint.
const CrashMidClearingFile = "mid_clearing_file"

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_POUR_PG_USER", "pour_app")
	pgCfg.Password = env("DRIZZLE_POUR_PG_PASSWORD", "pour_app")
	pgCfg.Database = env("DRIZZLE_POUR_PG_DATABASE", "pour")

	key, err := pan.KeyFromEnv()
	if err != nil {
		return Config{}, err
	}
	confirmTimeout, err := time.ParseDuration(env("DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT", "10m"))
	if err != nil {
		return Config{}, fmt.Errorf("DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT: %w", err)
	}
	point, marker, err := crashpoint.Load("DRIZZLE_POUR", CrashMidClearingFile)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	crashAfter, err := strconv.Atoi(env("DRIZZLE_POUR_CRASH_AFTER", "0"))
	if err != nil || crashAfter < 0 {
		return Config{}, fmt.Errorf("config: DRIZZLE_POUR_CRASH_AFTER must be a record count, or empty for half the file, got %q", os.Getenv("DRIZZLE_POUR_CRASH_AFTER"))
	}
	opsAuth, err := opsauth.FromEnv()
	if err != nil {
		return Config{}, err
	}
	pruneOutbox, err := prune.After("DRIZZLE_POUR_PRUNE_OUTBOX_AFTER", prune.OutboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Config{
		PG: pgCfg, PANKey: key, OpsAuth: opsAuth, PruneOutboxAfter: pruneOutbox,
		CrashPoint: point, CrashMarker: marker, CrashAfter: crashAfter,
		Addr:                  env("DRIZZLE_POUR_ADDR", "127.0.0.1:9121"),
		TemporalTarget:        env("DRIZZLE_TEMPORAL_TARGET", "localhost:7233"),
		NetworkSimURL:         env("DRIZZLE_NETWORK_SIM_URL", "http://127.0.0.1:8091"),
		LedgerTarget:          env("DRIZZLE_LEDGER_TARGET", "localhost:9101"),
		PolicyTarget:          env("DRIZZLE_POLICY_TARGET", "localhost:9111"),
		TreasuryTarget:        env("DRIZZLE_POUR_TREASURY_TARGET", "localhost:9131"),
		ReconTarget:           env("DRIZZLE_POUR_RECON_TARGET", "localhost:9151"),
		NetworkConfirmTimeout: confirmTimeout,
		CloseSchedule:         os.Getenv("DRIZZLE_POUR_CLOSE_SCHEDULE"),
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
