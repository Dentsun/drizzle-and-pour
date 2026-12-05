package config

import (
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	for _, v := range []string{"DRIZZLE_POLICY_PG_USER", "DRIZZLE_POLICY_PG_PASSWORD", "DRIZZLE_POLICY_PG_DATABASE", "DRIZZLE_KAFKA_BROKERS", "DRIZZLE_POLICY_ADDR", "DRIZZLE_POLICY_STUCK_AFTER"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PG.User != "policy_app" || cfg.PG.Database != "policy" || len(cfg.Brokers) != 1 || cfg.Brokers[0] != "localhost:19092" ||
		cfg.Addr != "127.0.0.1:9111" || cfg.StuckAfter != 744*time.Hour {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoad_BrokersAreCommaSeparated(t *testing.T) {
	t.Setenv("DRIZZLE_KAFKA_BROKERS", "a:1,b:2")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Brokers) != 2 || cfg.Brokers[1] != "b:2" {
		t.Fatalf("brokers = %v", cfg.Brokers)
	}
}

func TestLoad_BrokersAreTrimmedAndEmptyEntriesDropped(t *testing.T) {
	t.Setenv("DRIZZLE_KAFKA_BROKERS", "a:1, b:2,")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Brokers) != 2 || cfg.Brokers[0] != "a:1" || cfg.Brokers[1] != "b:2" {
		t.Fatalf("brokers = %q", cfg.Brokers)
	}
}

func TestLoad_StuckAfterMustBePositiveDuration(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1m"} {
		t.Setenv("DRIZZLE_POLICY_STUCK_AFTER", v)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_POLICY_STUCK_AFTER=%q was accepted", v)
		}
	}
}

func TestLoad_AddrAndStuckAfterFromEnv(t *testing.T) {
	t.Setenv("DRIZZLE_POLICY_ADDR", ":7000")
	t.Setenv("DRIZZLE_POLICY_STUCK_AFTER", "30s")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != ":7000" || cfg.StuckAfter != 30*time.Second {
		t.Fatalf("cfg = %+v", cfg)
	}
}
