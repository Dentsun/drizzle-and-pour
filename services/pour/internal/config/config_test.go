package config

import (
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	for _, v := range []string{
		"DRIZZLE_POUR_ADDR", "DRIZZLE_POUR_PG_USER", "DRIZZLE_POUR_PG_PASSWORD", "DRIZZLE_POUR_PG_DATABASE",
		"DRIZZLE_TEMPORAL_TARGET", "DRIZZLE_NETWORK_SIM_URL", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_POLICY_TARGET",
	} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9121" || cfg.PG.User != "pour_app" || cfg.PG.Password != "pour_app" || cfg.PG.Database != "pour" ||
		cfg.TemporalTarget != "localhost:7233" || cfg.NetworkSimURL != "http://127.0.0.1:8091" ||
		cfg.LedgerTarget != "localhost:9101" || cfg.PolicyTarget != "localhost:9111" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if len(cfg.PANKey) != pan.MinKeyBytes {
		t.Fatalf("PANKey is %d bytes, want %d", len(cfg.PANKey), pan.MinKeyBytes)
	}
}

func TestLoad_PANKeyRequired(t *testing.T) {
	for _, v := range []string{"", strings.Repeat("p", pan.MinKeyBytes-1)} {
		t.Setenv("DRIZZLE_PAN_HMAC_KEY", v)
		if _, err := Load(); err == nil {
			t.Fatalf("a %d-byte card number key was accepted", len(v))
		}
	}
}
