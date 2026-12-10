// Package config reads card-auth's DRIZZLE_ environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// MinPANKeyBytes is the shortest card number HMAC key accepted: the size of the hash output.
const MinPANKeyBytes = 32

// DefaultMarkBudget is the default for MarkBudget (ADR 0123): long enough to ride out a Postgres stall of the size
// that spends policy's 20 ms, and well inside the network's 2 s reply timeout.
const DefaultMarkBudget = 250 * time.Millisecond

// Config is card-auth's runtime configuration.
type Config struct {
	// PG connects as the card_auth_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_CARD_AUTH_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the ISO 8583 listen address (DRIZZLE_CARD_AUTH_ADDR, default 127.0.0.1:8583).
	Addr string
	// PANKey keys the HMAC that identifies a card (DRIZZLE_PAN_HMAC_KEY, required, at least 32 bytes). The variable's
	// bytes are used as they are, with no hex or base64 decoding, so accounts-api and card-auth hash alike (ADR 0042).
	PANKey []byte
	// PolicyTarget and LedgerTarget are the gRPC addresses of policy and the ledger.
	PolicyTarget, LedgerTarget string
	// Deadline is how long a message may take before the reply is 91 (DRIZZLE_CARD_AUTH_DEADLINE, default 80ms).
	Deadline time.Duration
	// PolicyBudget and LedgerBudget cap the policy call and each ledger call; the time left in Deadline caps them too.
	PolicyBudget, LedgerBudget time.Duration
	// VoidInterval is the tick of the void loop (DRIZZLE_CARD_AUTH_VOID_INTERVAL, default 250ms).
	VoidInterval time.Duration
	// MarkBudget bounds the void_pending write that precedes a 91 (DRIZZLE_CARD_AUTH_MARK_BUDGET, default DefaultMarkBudget).
	MarkBudget time.Duration
	// CardQueueDepth bounds the taps of one card waiting in line, the one calling included; a tap past it is answered 91
	// at once (DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH, default 32).
	CardQueueDepth int
	// PruneOutboxAfter is how long outbox rows are kept before the daily prune deletes them
	// (DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER, a Go duration, default 168h).
	PruneOutboxAfter time.Duration
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_CARD_AUTH_PG_USER", "card_auth_app")
	pgCfg.Password = env("DRIZZLE_CARD_AUTH_PG_PASSWORD", "card_auth_app")
	pgCfg.Database = env("DRIZZLE_CARD_AUTH_PG_DATABASE", "card_auth")

	key := []byte(os.Getenv("DRIZZLE_PAN_HMAC_KEY"))
	switch {
	case len(key) == 0:
		return Config{}, errors.New("config: DRIZZLE_PAN_HMAC_KEY is required")
	case len(key) < MinPANKeyBytes:
		return Config{}, fmt.Errorf("config: DRIZZLE_PAN_HMAC_KEY must be at least %d bytes", MinPANKeyBytes)
	}

	cfg := Config{
		PG: pgCfg, PANKey: key,
		Addr:         env("DRIZZLE_CARD_AUTH_ADDR", "127.0.0.1:8583"),
		PolicyTarget: env("DRIZZLE_POLICY_TARGET", "localhost:9111"),
		LedgerTarget: env("DRIZZLE_LEDGER_TARGET", "localhost:9101"),
	}
	for _, d := range []struct {
		name string
		def  string
		dst  *time.Duration
	}{
		{"DRIZZLE_CARD_AUTH_DEADLINE", "80ms", &cfg.Deadline},
		{"DRIZZLE_CARD_AUTH_POLICY_BUDGET", "20ms", &cfg.PolicyBudget},
		{"DRIZZLE_CARD_AUTH_LEDGER_BUDGET", "30ms", &cfg.LedgerBudget},
		{"DRIZZLE_CARD_AUTH_VOID_INTERVAL", "250ms", &cfg.VoidInterval},
		{"DRIZZLE_CARD_AUTH_MARK_BUDGET", DefaultMarkBudget.String(), &cfg.MarkBudget},
	} {
		v, err := time.ParseDuration(env(d.name, d.def))
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: %s must be a positive duration such as %s, got %q", d.name, d.def, os.Getenv(d.name))
		}
		*d.dst = v
	}
	depth, err := strconv.Atoi(env("DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH", "32"))
	if err != nil || depth < 1 {
		return Config{}, fmt.Errorf("config: DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH must be a positive integer, got %q", os.Getenv("DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH"))
	}
	cfg.CardQueueDepth = depth
	if cfg.PruneOutboxAfter, err = prune.After("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER", prune.OutboxAfter); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
