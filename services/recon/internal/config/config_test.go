package config

import (
	"slices"
	"testing"
	"time"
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

// Retention defaults to ADR 0114's windows; a zero or malformed value is refused.
func TestLoad_PruneRetention(t *testing.T) {
	t.Setenv("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER", "")
	t.Setenv("DRIZZLE_RECON_PRUNE_INBOX_AFTER", "")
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
	t.Setenv("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneOutboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER=48h: %v, %v", cfg.PruneOutboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER", "")
	t.Setenv("DRIZZLE_RECON_PRUNE_INBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneInboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_RECON_PRUNE_INBOX_AFTER=48h: %v, %v", cfg.PruneInboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_RECON_PRUNE_INBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_RECON_PRUNE_INBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_RECON_PRUNE_INBOX_AFTER", "")
}
