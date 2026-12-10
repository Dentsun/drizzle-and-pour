// Package config reads the ledger's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// Config is the ledger's runtime configuration.
type Config struct {
	// Addr is the gRPC listen address (DRIZZLE_LEDGER_ADDR, default :9101).
	Addr string
	// PG connects as the ledger_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user,
	// password and database come only from DRIZZLE_LEDGER_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// InvariantInterval is how often the invariant job checks the ledger (DRIZZLE_LEDGER_INVARIANT_INTERVAL, a Go
	// duration such as 30s, default 1m).
	InvariantInterval time.Duration
	// MetricsAddr is where the job's Prometheus metrics are served (DRIZZLE_LEDGER_METRICS_ADDR, default :9102).
	MetricsAddr string
	// CrashPoint is a chaos-test hook (DRIZZLE_LEDGER_CRASH_POINT): empty is off, after_commit_before_reply exits the
	// process once, right after a hold's transaction commits and before PlaceHold replies. CrashMarker
	// (DRIZZLE_LEDGER_CRASH_MARKER, required with it) is the file whose existence stops it firing again.
	CrashPoint, CrashMarker string
	// PruneOutboxAfter is how long outbox rows are kept before the daily prune deletes them
	// (DRIZZLE_LEDGER_PRUNE_OUTBOX_AFTER, a Go duration, default 168h).
	PruneOutboxAfter time.Duration
}

// CrashAfterCommitBeforeReply is the one known CrashPoint.
const CrashAfterCommitBeforeReply = "after_commit_before_reply"

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	cfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.User = env("DRIZZLE_LEDGER_PG_USER", "ledger_app")
	cfg.Password = env("DRIZZLE_LEDGER_PG_PASSWORD", "ledger_app")
	cfg.Database = env("DRIZZLE_LEDGER_PG_DATABASE", "ledger")
	interval, err := time.ParseDuration(env("DRIZZLE_LEDGER_INVARIANT_INTERVAL", "1m"))
	if err != nil || interval <= 0 {
		return Config{}, fmt.Errorf("config: DRIZZLE_LEDGER_INVARIANT_INTERVAL must be a positive duration such as 30s, got %q", os.Getenv("DRIZZLE_LEDGER_INVARIANT_INTERVAL"))
	}
	point, marker, err := crashpoint.Load("DRIZZLE_LEDGER", CrashAfterCommitBeforeReply)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	pruneOutbox, err := prune.After("DRIZZLE_LEDGER_PRUNE_OUTBOX_AFTER", prune.OutboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Config{
		Addr: env("DRIZZLE_LEDGER_ADDR", ":9101"), PG: cfg,
		InvariantInterval: interval, MetricsAddr: env("DRIZZLE_LEDGER_METRICS_ADDR", ":9102"),
		CrashPoint: point, CrashMarker: marker, PruneOutboxAfter: pruneOutbox,
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
