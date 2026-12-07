package config

import (
	"slices"
	"strings"
	"testing"
)

// setRequired sets every required variable to a valid value; a test then overrides the one it checks.
func setRequired(t *testing.T) {
	t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", strings.Repeat("k", MinJWTKeyBytes))
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	t.Setenv("DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET", strings.Repeat("w", MinWebhookSecretBytes))
}

func TestLoad_Defaults(t *testing.T) {
	setRequired(t)
	for _, v := range []string{"DRIZZLE_ACCOUNTS_ADDR", "DRIZZLE_ACCOUNTS_PG_USER", "DRIZZLE_ACCOUNTS_PG_PASSWORD", "DRIZZLE_ACCOUNTS_PG_DATABASE", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_TREASURY_TARGET", "DRIZZLE_KAFKA_BROKERS"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8090" || cfg.PG.User != "accounts_app" || cfg.PG.Database != "accounts" || cfg.LedgerTarget != "localhost:9101" || cfg.TreasuryTarget != "localhost:9131" || !slices.Equal(cfg.Brokers, []string{"localhost:19092"}) {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoad_JWTKeyRequiredAndLongEnough(t *testing.T) {
	setRequired(t)
	for _, key := range []string{"", strings.Repeat("k", MinJWTKeyBytes-1)} {
		t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", key)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte key was accepted", len(key))
		}
	}
}

// The key's bytes are used as they are, not decoded, so card-auth must read the variable the same way.
func TestLoad_PANKeyRequiredAndLongEnough_UsedAsRawBytes(t *testing.T) {
	setRequired(t)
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

// An empty secret would let anyone sign a bank webhook, so there is no default.
func TestLoad_BankWebhookSecretRequiredAndLongEnough(t *testing.T) {
	setRequired(t)
	for _, secret := range []string{"", strings.Repeat("w", MinWebhookSecretBytes-1)} {
		t.Setenv("DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET", secret)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte webhook secret was accepted", len(secret))
		}
	}
	t.Setenv("DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET", "dev-bank-webhook-secret-not-a-secret")
	cfg, err := Load()
	if err != nil || string(cfg.BankWebhookSecret) != "dev-bank-webhook-secret-not-a-secret" {
		t.Fatalf("BankWebhookSecret = %q (%v), want the variable's bytes", cfg.BankWebhookSecret, err)
	}
}

func TestLoad_Brokers(t *testing.T) {
	setRequired(t)
	t.Setenv("DRIZZLE_KAFKA_BROKERS", "a:1, b:2")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Brokers, []string{"a:1", "b:2"}) {
		t.Fatalf("brokers %q", cfg.Brokers)
	}
}
