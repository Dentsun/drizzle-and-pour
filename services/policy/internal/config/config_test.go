package config

import "testing"

func TestLoad_Defaults(t *testing.T) {
	for _, v := range []string{"DRIZZLE_POLICY_PG_USER", "DRIZZLE_POLICY_PG_PASSWORD", "DRIZZLE_POLICY_PG_DATABASE", "DRIZZLE_KAFKA_BROKERS"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PG.User != "policy_app" || cfg.PG.Database != "policy" || len(cfg.Brokers) != 1 || cfg.Brokers[0] != "localhost:19092" {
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
