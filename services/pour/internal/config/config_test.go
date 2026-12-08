package config

import (
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	for _, v := range []string{
		"DRIZZLE_POUR_ADDR", "DRIZZLE_POUR_PG_USER", "DRIZZLE_POUR_PG_PASSWORD", "DRIZZLE_POUR_PG_DATABASE",
		"DRIZZLE_TEMPORAL_TARGET", "DRIZZLE_NETWORK_SIM_URL", "DRIZZLE_LEDGER_TARGET", "DRIZZLE_POLICY_TARGET",
		"DRIZZLE_POUR_TREASURY_TARGET", "DRIZZLE_POUR_RECON_TARGET", "DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT", "DRIZZLE_POUR_CLOSE_SCHEDULE",
		"DRIZZLE_OPS_USER", "DRIZZLE_OPS_PASSWORD", "DRIZZLE_OPS_AUTH_REQUIRED",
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
	if cfg.TreasuryTarget != "localhost:9131" || cfg.ReconTarget != "localhost:9151" ||
		cfg.NetworkConfirmTimeout != 10*time.Minute || cfg.CloseSchedule != "" {
		t.Fatalf("settlement defaults: treasury %q, recon %q, confirm timeout %s, schedule %q",
			cfg.TreasuryTarget, cfg.ReconTarget, cfg.NetworkConfirmTimeout, cfg.CloseSchedule)
	}
	if len(cfg.PANKey) != pan.MinKeyBytes {
		t.Fatalf("PANKey is %d bytes, want %d", len(cfg.PANKey), pan.MinKeyBytes)
	}
}

func TestLoad_BadConfirmTimeout(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT", "ten minutes")
	if _, err := Load(); err == nil {
		t.Fatal("a confirm timeout that is not a duration was accepted")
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

func TestOpsAuth_RequiredButUnset_RefusesToStart(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("p", pan.MinKeyBytes))
	t.Setenv("DRIZZLE_OPS_USER", "")
	t.Setenv("DRIZZLE_OPS_PASSWORD", "")
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "1")
	if _, err := Load(); err == nil {
		t.Fatal("ops auth required with no password, and pour would start")
	}
}
