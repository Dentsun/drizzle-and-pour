package config

import (
	"strings"
	"testing"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", strings.Repeat("k", MinJWTKeyBytes))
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
	for _, key := range []string{"", strings.Repeat("k", MinJWTKeyBytes-1)} {
		t.Setenv("DRIZZLE_ACCOUNTS_JWT_KEY", key)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte key was accepted", len(key))
		}
	}
}
