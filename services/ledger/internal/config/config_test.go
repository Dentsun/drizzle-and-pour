package config

import (
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	for _, k := range []string{"LEDGER_ADDR", "LEDGER_PG_USER", "LEDGER_PG_PASSWORD", "LEDGER_PG_DATABASE", "PG_HOST", "PG_PORT"} {
		t.Setenv("DRIZZLE_"+k, "")
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr != ":9101" || got.PG.User != "ledger_app" || got.PG.Password != "ledger_app" || got.PG.Database != "ledger" ||
		got.PG.Host != "localhost" || got.PG.Port != 5432 {
		t.Fatalf("got %+v addr %s", got.PG, got.Addr)
	}
}

// DRIZZLE_PG_USER is the table owner in env.example: reading it would connect the service as the owner (INV-3).
func TestLoadIgnoresTheOwnerCredentials(t *testing.T) {
	t.Setenv("DRIZZLE_PG_USER", "drizzle")
	t.Setenv("DRIZZLE_PG_PASSWORD", "drizzle")
	t.Setenv("DRIZZLE_PG_DATABASE", "postgres")
	t.Setenv("DRIZZLE_LEDGER_PG_USER", "")
	t.Setenv("DRIZZLE_LEDGER_PG_PASSWORD", "")
	t.Setenv("DRIZZLE_LEDGER_PG_DATABASE", "")
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.PG.User != "ledger_app" || got.PG.Database != "ledger" {
		t.Fatalf("connects as %s to %s, want ledger_app to ledger", got.PG.User, got.PG.Database)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("DRIZZLE_LEDGER_ADDR", "127.0.0.1:19101")
	t.Setenv("DRIZZLE_LEDGER_PG_USER", "svc")
	t.Setenv("DRIZZLE_LEDGER_PG_PASSWORD", "s3")
	t.Setenv("DRIZZLE_LEDGER_PG_DATABASE", "ledger2")
	t.Setenv("DRIZZLE_PG_HOST", "db")
	t.Setenv("DRIZZLE_PG_PORT", "15432")
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr != "127.0.0.1:19101" || got.PG.User != "svc" || got.PG.Password != "s3" || got.PG.Database != "ledger2" ||
		got.PG.Host != "db" || got.PG.Port != 15432 {
		t.Fatalf("got %+v addr %s", got.PG, got.Addr)
	}
}

func TestLoadRejectsBadPort(t *testing.T) {
	t.Setenv("DRIZZLE_PG_PORT", "nope")
	if _, err := Load(); err == nil {
		t.Fatal("want error")
	}
}

func TestLoadInvariantJobSettings(t *testing.T) {
	t.Setenv("DRIZZLE_LEDGER_INVARIANT_INTERVAL", "")
	t.Setenv("DRIZZLE_LEDGER_METRICS_ADDR", "")
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.InvariantInterval != time.Minute || got.MetricsAddr != ":9102" {
		t.Fatalf("defaults: interval %s, metrics %s", got.InvariantInterval, got.MetricsAddr)
	}

	t.Setenv("DRIZZLE_LEDGER_INVARIANT_INTERVAL", "5s")
	t.Setenv("DRIZZLE_LEDGER_METRICS_ADDR", "127.0.0.1:19102")
	if got, err = Load(); err != nil || got.InvariantInterval != 5*time.Second || got.MetricsAddr != "127.0.0.1:19102" {
		t.Fatalf("overrides: %+v, %v", got, err)
	}
}

func TestLoadRejectsBadInvariantInterval(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1m", "60"} {
		t.Setenv("DRIZZLE_LEDGER_INVARIANT_INTERVAL", v)
		if _, err := Load(); err == nil {
			t.Errorf("interval %q: want error", v)
		}
	}
}
