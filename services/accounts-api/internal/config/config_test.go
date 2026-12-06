package config

import (
	"strings"
	"testing"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", strings.Repeat("k", MinJWTKeyBytes))
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	for _, v := range []string{"DRIZZLE_ACCOUNTS_ADDR", "DRIZZLE_ACCOUNTS_PG_USER", "DRIZZLE_ACCOUNTS_PG_PASSWORD", "DRIZZLE_ACCOUNTS_PG_DATABASE", "DRIZZLE_LEDGER_TARGET"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8090" || cfg.PG.User != "accounts_app" || cfg.PG.Database != "accounts" || cfg.LedgerTarget != "localhost:9101" {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoad_JWTKeyRequiredAndLongEnough(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", MinPANKeyBytes))
	for _, key := range []string{"", strings.Repeat("k", MinJWTKeyBytes-1)} {
		t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", key)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte key was accepted", len(key))
		}
	}
}

// The key's bytes are used as they are, not decoded, so card-auth must read the variable the same way.
func TestLoad_PANKeyRequiredAndLongEnough_UsedAsRawBytes(t *testing.T) {
	t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", strings.Repeat("k", MinJWTKeyBytes))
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
