package config

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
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

// anvilAccount4Key is the published development key of Anvil's account 4, the default settlement wallet; never for real funds.
const anvilAccount4Key = "0x47e179ec197488593b187f80a00eb0da91f1b9d0b13f8733639f19c30a34926a" //nolint:gosec // a published Anvil dev key; gitleaks:allow

// clearPayoutEnv unsets what the payout settings depend on, so a developer's shell cannot change a test.
func clearPayoutEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{"DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY", "DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS", "DRIZZLE_NETWORK_SIM_CHAIN_ID",
		"DRIZZLE_NETWORK_SIM_MERCHANT_PAYOUTS", "DRIZZLE_NETWORK_SIM_CRASH_POINT", "DRIZZLE_NETWORK_SIM_CRASH_MARKER"} {
		t.Setenv(v, "")
	}
}

func TestLoad_SettlementKeyUnsetMeansPayoutsOff(t *testing.T) {
	clearPayoutEnv(t)
	cfg, err := Load()
	if err != nil || cfg.SettlementKey != nil {
		t.Fatalf("unset key: payouts on = %v, err %v; want off", cfg.SettlementKey != nil, err)
	}
}

func TestLoad_AnvilDevKeyDerivesTheDefaultSettlementAddress(t *testing.T) {
	clearPayoutEnv(t)
	for _, key := range []string{anvilAccount4Key, strings.TrimPrefix(anvilAccount4Key, "0x")} {
		t.Setenv("DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY", key)
		cfg, err := Load()
		if err != nil || cfg.SettlementKey == nil {
			t.Fatalf("dev key refused: %v", err)
		}
		if got := crypto.PubkeyToAddress(cfg.SettlementKey.PublicKey); got != common.HexToAddress("0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65") {
			t.Fatalf("dev key derives %s, want Anvil's account 4", got)
		}
	}
}

func TestLoad_SettlementKeyForAnotherAddressRefused(t *testing.T) {
	clearPayoutEnv(t)
	t.Setenv("DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS", "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	t.Setenv("DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY", anvilAccount4Key)
	_, err := Load()
	if err == nil {
		t.Fatal("a key for another wallet was accepted")
	}
	if strings.Contains(err.Error(), strings.TrimPrefix(anvilAccount4Key, "0x")[:8]) {
		t.Fatalf("the error repeats the key: %v", err)
	}
}

func TestLoad_MalformedSettlementKeyRefusedWithoutEchoingIt(t *testing.T) {
	clearPayoutEnv(t)
	for _, bad := range []string{
		anvilAccount4Key[:65],                             // 63 hex digits
		anvilAccount4Key + "0",                            // 65
		"0x" + strings.Repeat("g", 64),                    // not hex
		strings.Repeat("0", 64),                           // zero, not a key
		"0x" + strings.Repeat("f", 64),                    // above the curve order
		" " + anvilAccount4Key,                            // stray space
		"0X" + strings.TrimPrefix(anvilAccount4Key, "0x"), // capital X
	} {
		t.Setenv("DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY", bad)
		_, err := Load()
		if err == nil {
			t.Errorf("key of length %d was accepted", len(bad))
			continue
		}
		if msg := err.Error(); strings.Contains(msg, strings.TrimSpace(bad)) || strings.Contains(msg, "gggg") || strings.Contains(msg, "47e179ec") {
			t.Errorf("the error repeats the key: %v", err)
		}
	}
}

func TestLoad_AnvilDevKeyRefusedOffTheLocalChain(t *testing.T) {
	clearPayoutEnv(t)
	t.Setenv("DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY", anvilAccount4Key)
	t.Setenv("DRIZZLE_NETWORK_SIM_CHAIN_ID", "84532")
	if _, err := Load(); err == nil {
		t.Fatal("the published dev key was accepted on chain 84532")
	}
}

func TestLoad_MerchantPayoutsDefaultIsTheShopWallet(t *testing.T) {
	clearPayoutEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]common.Address{"SHOP30000000001": common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")}
	if !maps.Equal(cfg.MerchantPayouts, want) {
		t.Fatalf("default payouts %v, want %v", cfg.MerchantPayouts, want)
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_PAYOUTS", "SHOP30000000001=0x90F79bf6EB2c4f870365E785982E1f101E93b906, SIMGROCER000001=0x976EA74026E726554dB657fA54763abd0C3a0aa9")
	if cfg, err = Load(); err != nil || len(cfg.MerchantPayouts) != 2 ||
		cfg.MerchantPayouts["SIMGROCER000001"] != common.HexToAddress("0x976EA74026E726554dB657fA54763abd0C3a0aa9") {
		t.Fatalf("two payouts: %v %v", cfg.MerchantPayouts, err)
	}
}

func TestLoad_MerchantPayoutsRefusesBadEntries(t *testing.T) {
	clearPayoutEnv(t)
	for name, bad := range map[string]string{
		"repeat":             "A=0x90F79bf6EB2c4f870365E785982E1f101E93b906,A=0x976EA74026E726554dB657fA54763abd0C3a0aa9",
		"malformed":          "A=0x90F79bf6EB2c4f870365E785982E1f101E93b90",
		"no 0x":              "A=90F79bf6EB2c4f870365E785982E1f101E93b906",
		"no ID":              "=0x90F79bf6EB2c4f870365E785982E1f101E93b906",
		"no address":         "A",
		"zero address":       "A=0x0000000000000000000000000000000000000000",
		"settlement address": "A=0x15d34aaf54267db7d7c367839aaf71a00a2c6a65",
	} {
		t.Setenv("DRIZZLE_NETWORK_SIM_MERCHANT_PAYOUTS", bad)
		if _, err := Load(); err == nil {
			t.Errorf("%s: %q was accepted", name, bad)
		}
	}
}

func TestLoad_CrashPointOffUnlessConfigured(t *testing.T) {
	clearPayoutEnv(t)
	cfg, err := Load()
	if err != nil || cfg.CrashPoint != "" || cfg.CrashMarker != "" {
		t.Fatalf("unset: point %q marker %q err %v; want off", cfg.CrashPoint, cfg.CrashMarker, err)
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_CRASH_POINT", CrashAfterPayoutStore)
	if _, err := Load(); err == nil {
		t.Fatal("a crash point without a marker was accepted")
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_CRASH_MARKER", "/tmp/crashed")
	if cfg, err = Load(); err != nil || cfg.CrashPoint != CrashAfterPayoutStore || cfg.CrashMarker != "/tmp/crashed" {
		t.Fatalf("set: point %q marker %q err %v", cfg.CrashPoint, cfg.CrashMarker, err)
	}
	t.Setenv("DRIZZLE_NETWORK_SIM_CRASH_POINT", "after_something_else")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown crash point was accepted")
	}
}
