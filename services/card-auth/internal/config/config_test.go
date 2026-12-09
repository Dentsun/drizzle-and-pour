package config

import (
	"strings"
	"testing"
	"time"
)

var durationVars = []string{
	"DRIZZLE_CARD_AUTH_DEADLINE", "DRIZZLE_CARD_AUTH_POLICY_BUDGET", "DRIZZLE_CARD_AUTH_LEDGER_BUDGET", "DRIZZLE_CARD_AUTH_VOID_INTERVAL", "DRIZZLE_CARD_AUTH_MARK_BUDGET",
}

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	for _, v := range append([]string{
		"DRIZZLE_CARD_AUTH_ADDR", "DRIZZLE_CARD_AUTH_PG_USER", "DRIZZLE_CARD_AUTH_PG_PASSWORD", "DRIZZLE_CARD_AUTH_PG_DATABASE",
		"DRIZZLE_POLICY_TARGET", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH",
	}, durationVars...) {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8583" || cfg.PG.User != "card_auth_app" || cfg.PG.Password != "card_auth_app" || cfg.PG.Database != "card_auth" ||
		cfg.PolicyTarget != "localhost:9111" || cfg.LedgerTarget != "localhost:9101" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.Deadline != 80*time.Millisecond || cfg.PolicyBudget != 20*time.Millisecond || cfg.LedgerBudget != 30*time.Millisecond || cfg.VoidInterval != 250*time.Millisecond || cfg.MarkBudget != 250*time.Millisecond {
		t.Fatalf("duration defaults: %+v", cfg)
	}
	if cfg.CardQueueDepth != 32 {
		t.Fatalf("card queue depth %d, want 32", cfg.CardQueueDepth)
	}
}

func TestLoad_CardQueueDepth_PositiveInteger(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	for _, bad := range []string{"0", "-1", "deep", "1.5"} {
		t.Setenv("DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH", "5")
	if cfg, err := Load(); err != nil || cfg.CardQueueDepth != 5 {
		t.Fatalf("depth 5: got %d, %v", cfg.CardQueueDepth, err)
	}
}

func TestLoad_BadDurationsRefused(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	for _, name := range durationVars {
		for _, bad := range []string{"0", "0s", "-5ms", "fast", "20"} {
			t.Setenv(name, bad)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q was accepted", name, bad)
			}
		}
		t.Setenv(name, "")
	}
}

// The key's bytes are used as they are, not decoded, so card-auth hashes like accounts-api (ADR 0042).
func TestLoad_PANKeyRequiredAndLongEnough_UsedAsRawBytes(t *testing.T) {
	for _, key := range []string{"", strings.Repeat("p", MinPANKeyBytes-1)} {
		t.Setenv("DRIZZLE_PAN_HMAC_KEY", key)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte card number key was accepted", len(key))
		}
	}
	raw := strings.Repeat("ab", MinPANKeyBytes/2) // looks like hex; stays text
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", raw)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.PANKey) != raw {
		t.Fatalf("PANKey = %q, want the variable's bytes as they are", cfg.PANKey)
	}
}

// Retention defaults to ADR 0114's windows; a zero or malformed value is refused.
func TestLoad_PruneRetention(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	t.Setenv("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PruneOutboxAfter != 168*time.Hour {
		t.Errorf("PruneOutboxAfter = %v, want 168h", cfg.PruneOutboxAfter)
	}
	t.Setenv("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneOutboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER=48h: %v, %v", cfg.PruneOutboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER", "")
}
