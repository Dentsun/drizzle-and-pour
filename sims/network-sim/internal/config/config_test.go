package config

import (
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	for _, v := range []string{
		"DRIZZLE_NETWORK_SIM_ADDR", "DRIZZLE_NETWORK_SIM_PG_USER", "DRIZZLE_NETWORK_SIM_PG_PASSWORD", "DRIZZLE_NETWORK_SIM_PG_DATABASE",
		"DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR", "DRIZZLE_NETWORK_SIM_ACQUIRER_ID", "DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT",
	} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8091" || cfg.PG.User != "network_sim_app" || cfg.PG.Password != "network_sim_app" || cfg.PG.Database != "network_sim" ||
		cfg.CardAuthAddr != "127.0.0.1:8583" || cfg.AcquirerID != "100001" || cfg.ReplyTimeout != 2*time.Second {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoad_BadValuesRefused(t *testing.T) {
	for name, bad := range map[string][]string{
		"DRIZZLE_NETWORK_SIM_ACQUIRER_ID":   {"12ab", "123456789012"},
		"DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT": {"0", "-1s", "soon", "2"},
	} {
		for _, v := range bad {
			t.Setenv(name, v)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q was accepted", name, v)
			}
		}
		t.Setenv(name, "")
	}
}
