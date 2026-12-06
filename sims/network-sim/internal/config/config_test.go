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

func TestLoad_MerchantKeys(t *testing.T) {
	t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS", "")
	cfg, err := Load()
	if err != nil || len(cfg.MerchantKeys) != 1 || cfg.MerchantKeys["SHOP30000000001"] == "" || !cfg.DevMerchantKeys {
		t.Fatalf("default: %v %v, want the Shop3 development key only", cfg.MerchantKeys, err)
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS", "SHOP30000000001=aaaaaaaaaaaaaaaaaaaaaaaa, SIMGROCER000001=bbbbbbbbbbbbbbbbbbbbbbbb")
	cfg, err = Load()
	if err != nil || len(cfg.MerchantKeys) != 2 || cfg.MerchantKeys["SIMGROCER000001"] != "bbbbbbbbbbbbbbbbbbbbbbbb" || cfg.DevMerchantKeys {
		t.Errorf("two keys: %v %v", cfg.MerchantKeys, err)
	}
	for _, bad := range []string{"SHOP30000000001", "=aaaaaaaaaaaaaaaaaaaaaaaa", "SHOP30000000001=short", "A=aaaaaaaaaaaaaaaaaaaaaaaa,A=bbbbbbbbbbbbbbbbbbbbbbbb", "A=aaaaaaaaaaaaaaaaaaaaaaaa,B=aaaaaaaaaaaaaaaaaaaaaaaa"} {
		t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=%q was accepted", bad)
		}
	}
}
