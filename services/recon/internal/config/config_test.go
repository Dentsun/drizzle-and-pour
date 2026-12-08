package config

import (
	"slices"
	"testing"
)

func TestLoad_Defaults(t *testing.T) {
	for _, v := range []string{
		"DRIZZLE_RECON_ADDR", "DRIZZLE_RECON_PG_USER", "DRIZZLE_RECON_PG_PASSWORD", "DRIZZLE_RECON_PG_DATABASE", "DRIZZLE_KAFKA_BROKERS",
		"DRIZZLE_LEDGER_TARGET", "DRIZZLE_POUR_TARGET", "DRIZZLE_TREASURY_TARGET", "DRIZZLE_NETWORK_SIM_URL",
		"DRIZZLE_RECON_BANK_SIM_TARGET", "DRIZZLE_OPS_USER", "DRIZZLE_OPS_PASSWORD", "DRIZZLE_OPS_AUTH_REQUIRED",
		"DRIZZLE_RECON_METRICS_PG_USER", "DRIZZLE_RECON_METRICS_PG_PASSWORD", "DRIZZLE_RECON_METRICS_PG_DATABASE",
	} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9151" || cfg.PG.User != "recon_app" || cfg.PG.Password != "recon_app" || cfg.PG.Database != "recon" ||
		!slices.Equal(cfg.Brokers, []string{"localhost:19092"}) || cfg.LedgerTarget != "localhost:9101" || cfg.PourTarget != "localhost:9121" ||
		cfg.TreasuryTarget != "localhost:9131" || cfg.NetworkSimURL != "http://127.0.0.1:8091" ||
		cfg.BankSimURL != "" {
		t.Fatalf("defaults: %+v", cfg)
	}
	m := cfg.MetricsPG
	if m.User != "drizzle_metrics" || m.Password != "drizzle_metrics" || m.Database != "ledger" || m.Host != cfg.PG.Host || m.Port != cfg.PG.Port {
		t.Fatalf("metrics login: %+v, want drizzle_metrics on the ledger database at recon's host and port", m)
	}
}

func TestLoad_Brokers(t *testing.T) {
	t.Setenv("DRIZZLE_KAFKA_BROKERS", "a:1, b:2,")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Brokers, []string{"a:1", "b:2"}) {
		t.Fatalf("brokers %q", cfg.Brokers)
	}
}

func TestOpsAuth_RequiredButUnset_RefusesToStart(t *testing.T) {
	t.Setenv("DRIZZLE_OPS_USER", "")
	t.Setenv("DRIZZLE_OPS_PASSWORD", "")
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "1")
	if _, err := Load(); err == nil {
		t.Fatal("ops auth required with no password, and recon would start")
	}
}
