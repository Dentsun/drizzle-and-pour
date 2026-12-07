package config

import (
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

var vars = []string{
	"DRIZZLE_TREASURY_ADDR", "DRIZZLE_TREASURY_PG_USER", "DRIZZLE_TREASURY_PG_PASSWORD", "DRIZZLE_TREASURY_PG_DATABASE",
	"DRIZZLE_TEMPORAL_TARGET", "DRIZZLE_SIGNER_TARGET", "DRIZZLE_CHAIN_ID", "DRIZZLE_CHAIN_RPC_URL", "DRIZZLE_USDC_ADDRESS",
	"DRIZZLE_TREASURY_CONFIRMATIONS", "DRIZZLE_TREASURY_STUCK_AFTER", "DRIZZLE_TREASURY_BUFFER_MINOR",
	"DRIZZLE_LEDGER_TARGET", "DRIZZLE_TREASURY_CAPITAL_SOURCES", "DRIZZLE_TREASURY_EIP712_NAME", "DRIZZLE_TREASURY_EIP712_VERSION",
}

func clearEnv(t *testing.T) {
	for _, v := range vars {
		t.Setenv(v, "")
	}
}

func TestLoad_Defaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9131" || cfg.PG.User != "treasury_app" || cfg.PG.Password != "treasury_app" ||
		cfg.PG.Database != "treasury" || cfg.TemporalTarget != "localhost:7233" || cfg.SignerTarget != "localhost:9141" ||
		cfg.ChainID != 31337 || cfg.ChainRPCURL != "http://127.0.0.1:8545" ||
		cfg.USDC.Hex() != "0x5FbDB2315678afecb367f032d93F642f64180aa3" || cfg.Confirmations != 10 ||
		cfg.StuckAfter != 2*time.Minute || cfg.BufferMinor != 5000 || cfg.LedgerTarget != "localhost:9101" ||
		!slices.Equal(cfg.CapitalSources, []common.Address{{}}) || cfg.TokenName != "USDC" || cfg.TokenVersion != "2" {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoad_BadValues_Error(t *testing.T) {
	for _, c := range []struct{ name, value string }{
		{"DRIZZLE_CHAIN_ID", "abc"},
		{"DRIZZLE_CHAIN_ID", "0"},
		{"DRIZZLE_USDC_ADDRESS", "0x123"},
		{"DRIZZLE_TREASURY_CONFIRMATIONS", "0"},
		{"DRIZZLE_TREASURY_CONFIRMATIONS", "ten"},
		{"DRIZZLE_TREASURY_STUCK_AFTER", "0s"},
		{"DRIZZLE_TREASURY_STUCK_AFTER", "-1m"},
		{"DRIZZLE_TREASURY_STUCK_AFTER", "120"},
		{"DRIZZLE_TREASURY_BUFFER_MINOR", "-1"},
		{"DRIZZLE_TREASURY_BUFFER_MINOR", "1.5"},
		{"DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x123"},
		{"DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x0000000000000000000000000000000000000000,bob"},
	} {
		t.Run(c.name+"="+c.value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(c.name, c.value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%q was accepted", c.name, c.value)
			}
		})
	}
}

func TestLoad_CapitalSources_ReplaceDefault(t *testing.T) {
	clearEnv(t)
	a, b := "0x00000000000000000000000000000000000000Aa", "0x00000000000000000000000000000000000000bB"
	t.Setenv("DRIZZLE_TREASURY_CAPITAL_SOURCES", a+", "+b)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []common.Address{common.HexToAddress(a), common.HexToAddress(b)}; !slices.Equal(cfg.CapitalSources, want) {
		t.Fatalf("capital sources %v, want %v without the zero address", cfg.CapitalSources, want)
	}
}
