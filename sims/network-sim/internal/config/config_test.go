package config

import (
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	for _, v := range []string{
		"DRIZZLE_NETWORK_SIM_ADDR", "DRIZZLE_NETWORK_SIM_PG_USER", "DRIZZLE_NETWORK_SIM_PG_PASSWORD", "DRIZZLE_NETWORK_SIM_PG_DATABASE",
		"DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR", "DRIZZLE_NETWORK_SIM_ACQUIRER_ID", "DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT",
		"DRIZZLE_NETWORK_SIM_INTERCHANGE", "DRIZZLE_NETWORK_SIM_CHAIN_ID", "DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS",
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
	if cfg.ChainID != 31337 || cfg.SettlementAddress != "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65" {
		t.Fatalf("clearing defaults: chain %d, address %q", cfg.ChainID, cfg.SettlementAddress)
	}
}

func TestConfig_DefaultsToRules(t *testing.T) {
	t.Setenv("DRIZZLE_NETWORK_SIM_INTERCHANGE", "")
	cfg, err := Load()
	if err != nil || cfg.Interchange != "rules" {
		t.Fatalf("interchange %q (%v), want rules", cfg.Interchange, err)
	}
	for _, mode := range []string{"rules", "flat", "off"} {
		t.Setenv("DRIZZLE_NETWORK_SIM_INTERCHANGE", mode)
		if cfg, err := Load(); err != nil || cfg.Interchange != mode {
			t.Errorf("%s: %q (%v)", mode, cfg.Interchange, err)
		}
	}
}

func TestConfig_DefaultsToLocalAnvil(t *testing.T) {
	for _, v := range []string{"DRIZZLE_NETWORK_SIM_CHAIN_ID", "DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS", "DRIZZLE_NETWORK_SIM_RPC_URL", "DRIZZLE_NETWORK_SIM_TOKEN_ADDRESS"} {
		t.Setenv(v, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChainID != 31337 || cfg.RPCURL != "http://127.0.0.1:8545" || cfg.TokenAddress != "0x5FbDB2315678afecb367f032d93F642f64180aa3" ||
		cfg.SettlementAddress != "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65" {
		t.Fatalf("chain defaults: chain %d, rpc %q, token %q, settlement %q", cfg.ChainID, cfg.RPCURL, cfg.TokenAddress, cfg.SettlementAddress)
	}
}

func TestLoad_BadValuesRefused(t *testing.T) {
	for name, bad := range map[string][]string{
		"DRIZZLE_NETWORK_SIM_ACQUIRER_ID":        {"12ab", "123456789012"},
		"DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT":      {"0", "-1s", "soon", "2"},
		"DRIZZLE_NETWORK_SIM_INTERCHANGE":        {"on", "FLAT", "RULES", "1"},
		"DRIZZLE_NETWORK_SIM_CHAIN_ID":           {"0", "-1", "base", "1.5"},
		"DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS": {"0x123", "15d34AAf54267DB7D7c367839AAf71A00a2C6A65", "0xZZd34AAf54267DB7D7c367839AAf71A00a2C6A65"},
		"DRIZZLE_NETWORK_SIM_TOKEN_ADDRESS":      {"0x123", "5FbDB2315678afecb367f032d93F642f64180aa3"},
		"DRIZZLE_NETWORK_SIM_RPC_URL":            {"127.0.0.1:8545", "ftp://127.0.0.1:8545", "http://", "ws://127.0.0.1:8545", "wss://rpc.example"},
		"DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS": {
			"SHOP30000000001", "=http://localhost:8082", "SHOP30000000001=*", "SHOP30000000001=null", "SHOP30000000001=localhost:8082",
			"SHOP30000000001=http://localhost:8082/", "SHOP30000000001=http://localhost:8082/bag", "SHOP30000000001=http://localhost:8082?a=1",
			"SHOP30000000001=ftp://localhost", "SHOP30000000001=HTTP://LOCALHOST:8082", "SHOP30000000001=http://user@localhost:8082",
			"SHOP30000000001=http://localhost:8082,SHOP30000000001=http://localhost:8082", "SHOP30000000001=http://localhost:80", "SHOP30000000001=https://shop.example:443",
		},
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
