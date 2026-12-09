package config

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

// setRequired sets every required variable to a valid value; a test then overrides the one it checks.
func setRequired(t *testing.T) {
	t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", strings.Repeat("k", MinJWTKeyBytes))
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	t.Setenv("DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET", strings.Repeat("w", MinWebhookSecretBytes))
}

func TestLoad_Defaults(t *testing.T) {
	setRequired(t)
	for _, v := range []string{"DRIZZLE_ACCOUNTS_ADDR", "DRIZZLE_ACCOUNTS_PG_USER", "DRIZZLE_ACCOUNTS_PG_PASSWORD", "DRIZZLE_ACCOUNTS_PG_DATABASE", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_TREASURY_TARGET", "DRIZZLE_KAFKA_BROKERS",
		"DRIZZLE_TRUST_FORWARDED_FOR", "DRIZZLE_TRUSTED_PROXIES", "DRIZZLE_ACCOUNTS_IP_BURST"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8090" || cfg.PG.User != "accounts_app" || cfg.PG.Database != "accounts" || cfg.LedgerTarget != "localhost:9101" || cfg.TreasuryTarget != "localhost:9131" || !slices.Equal(cfg.Brokers, []string{"localhost:19092"}) ||
		cfg.TrustedProxies != nil || cfg.IPBurst != 0 {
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

// X-Forwarded-For is read only from the listed proxies, and only when the flag says so: a flag without a list, or a list
// without the flag, is a mistake that refuses to start rather than a silent default.
func TestLoad_TrustForwardedFor(t *testing.T) {
	setRequired(t)
	for name, env := range map[string][2]string{ // flag, list
		"the flag without a list": {"1", ""},
		"a list without the flag": {"", "10.42.0.0/16"},
		"a list that is not CIDR": {"1", "10.42.0.1"},
		"a flag that is not bool": {"yes", "10.42.0.0/16"},
	} {
		t.Setenv("DRIZZLE_TRUST_FORWARDED_FOR", env[0])
		t.Setenv("DRIZZLE_TRUSTED_PROXIES", env[1])
		if _, err := Load(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	t.Setenv("DRIZZLE_TRUST_FORWARDED_FOR", "1")
	t.Setenv("DRIZZLE_TRUSTED_PROXIES", "10.42.0.0/16, 127.0.0.1/32")
	cfg, err := Load()
	if err != nil || len(cfg.TrustedProxies) != 2 || cfg.TrustedProxies[0] != netip.MustParsePrefix("10.42.0.0/16") {
		t.Fatalf("TrustedProxies = %v (%v)", cfg.TrustedProxies, err)
	}
}

func TestLoad_IPBurst(t *testing.T) {
	setRequired(t)
	for _, v := range []string{"0", "-1", "many"} {
		t.Setenv("DRIZZLE_ACCOUNTS_IP_BURST", v)
		if _, err := Load(); err == nil {
			t.Errorf("burst %q accepted", v)
		}
	}
	t.Setenv("DRIZZLE_ACCOUNTS_IP_BURST", "500")
	if cfg, err := Load(); err != nil || cfg.IPBurst != 500 {
		t.Fatalf("IPBurst = %d (%v), want 500", cfg.IPBurst, err)
	}
}

// Retention defaults to ADR 0114's windows; a zero or malformed value is refused.
func TestLoad_PruneRetention(t *testing.T) {
	setRequired(t)
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER", "")
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PruneOutboxAfter != 168*time.Hour {
		t.Errorf("PruneOutboxAfter = %v, want 168h", cfg.PruneOutboxAfter)
	}
	if cfg.PruneInboxAfter != 336*time.Hour {
		t.Errorf("PruneInboxAfter = %v, want 336h", cfg.PruneInboxAfter)
	}
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneOutboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER=48h: %v, %v", cfg.PruneOutboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER", "")
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneInboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER=48h: %v, %v", cfg.PruneInboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER", "")
}
