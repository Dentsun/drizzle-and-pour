// Package config reads policy's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// Config is policy's runtime configuration.
type Config struct {
	// PG connects as the policy_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_POLICY_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_POLICY_ADDR, default 127.0.0.1:9111).
	Addr string
	// StuckAfter is how long a reservation may stay open before the stuck-reservation gauge counts it
	// (DRIZZLE_POLICY_STUCK_AFTER, a Go duration, default 744h: 31 days, past the longest hold life of 30 days).
	StuckAfter time.Duration
	// PruneInboxAfter is how long inbox rows are kept before the daily prune deletes them
	// (DRIZZLE_POLICY_PRUNE_INBOX_AFTER, a Go duration, default 336h).
	PruneInboxAfter time.Duration
	// Brokers are the Kafka bootstrap servers (DRIZZLE_KAFKA_BROKERS, comma separated, default localhost:19092).
	Brokers []string
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	cfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.User = env("DRIZZLE_POLICY_PG_USER", "policy_app")
	cfg.Password = env("DRIZZLE_POLICY_PG_PASSWORD", "policy_app")
	cfg.Database = env("DRIZZLE_POLICY_PG_DATABASE", "policy")
	stuckAfter, err := time.ParseDuration(env("DRIZZLE_POLICY_STUCK_AFTER", "744h"))
	if err != nil || stuckAfter <= 0 {
		return Config{}, fmt.Errorf("config: DRIZZLE_POLICY_STUCK_AFTER must be a positive duration such as 5m, got %q", os.Getenv("DRIZZLE_POLICY_STUCK_AFTER"))
	}
	pruneInbox, err := prune.After("DRIZZLE_POLICY_PRUNE_INBOX_AFTER", prune.InboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Config{
		Addr: env("DRIZZLE_POLICY_ADDR", "127.0.0.1:9111"), StuckAfter: stuckAfter, PruneInboxAfter: pruneInbox, PG: cfg,
		Brokers: brokers(env("DRIZZLE_KAFKA_BROKERS", "localhost:19092")),
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func brokers(list string) []string {
	var out []string
	for _, b := range strings.Split(list, ",") {
		if b = strings.TrimSpace(b); b != "" {
			out = append(out, b)
		}
	}
	return out
}
