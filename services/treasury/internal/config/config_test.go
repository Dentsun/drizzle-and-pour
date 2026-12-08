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
	"DRIZZLE_TREASURY_CONFIRM_TIMEOUT", "DRIZZLE_TREASURY_MAX_ATTEMPTS",
	"DRIZZLE_LEDGER_TARGET", "DRIZZLE_TREASURY_CAPITAL_SOURCES", "DRIZZLE_TREASURY_EIP712_NAME", "DRIZZLE_TREASURY_EIP712_VERSION",
	"DRIZZLE_TREASURY_CRASH_POINT", "DRIZZLE_TREASURY_CRASH_MARKER",
	"DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", "DRIZZLE_TREASURY_RAMP_BANK_SIM_URL",
}

const provider = "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc"

func TestRamp_Config_Defaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RampProvider != (common.Address{}) || cfg.RampBankSimURL != "http://127.0.0.1:9161" {
		t.Fatalf("ramp provider %s, bank-sim %q: want off and http://127.0.0.1:9161", cfg.RampProvider, cfg.RampBankSimURL)
	}
	t.Setenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", provider)
	t.Setenv("DRIZZLE_TREASURY_RAMP_BANK_SIM_URL", "http://bank-sim:9161")
	if cfg, err = Load(); err != nil || cfg.RampProvider != common.HexToAddress(provider) || cfg.RampBankSimURL != "http://bank-sim:9161" {
		t.Fatalf("cfg %s %q, err %v: want the provider and bank-sim set", cfg.RampProvider, cfg.RampBankSimURL, err)
	}
	t.Setenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", "0x123")
	if _, err := Load(); err == nil {
		t.Fatal("a malformed provider address was accepted")
	}
}

func TestRamp_Config_ProviderOnOtherChain_Refused(t *testing.T) {
	clearEnv(t)
	t.Setenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", provider)
	t.Setenv("DRIZZLE_CHAIN_ID", "1")
	if _, err := Load(); err == nil {
		t.Fatal("a ramp provider on chain 1 was accepted")
	}
	t.Setenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", "")
	if _, err := Load(); err != nil {
		t.Fatalf("chain 1 with the ramp off: %v", err)
	}
}

func TestRamp_Config_ProviderInCapitalSources_Refused(t *testing.T) {
	clearEnv(t)
	t.Setenv("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", provider)
	t.Setenv("DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x0000000000000000000000000000000000000000,"+provider)
	if _, err := Load(); err == nil {
		t.Fatal("a ramp provider listed as a capital source was accepted")
	}
}

// clearEnv unsets every variable, then sets the signer-link certificates, which have no default.
func clearEnv(t *testing.T) {
	for _, v := range vars {
		t.Setenv(v, "")
	}
	t.Setenv("DRIZZLE_TREASURY_TLS_CERT", "/certs/treasury.pem")
	t.Setenv("DRIZZLE_TREASURY_TLS_KEY", "/certs/treasury-key.pem")
	t.Setenv("DRIZZLE_TREASURY_TLS_CA", "/certs/ca.pem")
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
		cfg.StuckAfter != 2*time.Minute || cfg.ConfirmTimeout != 30*time.Minute || cfg.MaxAttempts != 5 || cfg.BufferMinor != 5000 || cfg.LedgerTarget != "localhost:9101" ||
		!slices.Equal(cfg.CapitalSources, []common.Address{{}}) || cfg.TokenName != "USDC" || cfg.TokenVersion != "2" ||
		cfg.SignerTLS != (SignerTLS{Cert: "/certs/treasury.pem", Key: "/certs/treasury-key.pem", CA: "/certs/ca.pem"}) {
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
		{"DRIZZLE_TREASURY_CONFIRM_TIMEOUT", "0"},
		{"DRIZZLE_TREASURY_CONFIRM_TIMEOUT", "-1m"},
		{"DRIZZLE_TREASURY_CONFIRM_TIMEOUT", "abc"},
		{"DRIZZLE_TREASURY_MAX_ATTEMPTS", "0"},
		{"DRIZZLE_TREASURY_MAX_ATTEMPTS", "-1"},
		{"DRIZZLE_TREASURY_MAX_ATTEMPTS", "abc"},
		{"DRIZZLE_TREASURY_BUFFER_MINOR", "-1"},
		{"DRIZZLE_TREASURY_BUFFER_MINOR", "1.5"},
		{"DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x123"},
		{"DRIZZLE_TREASURY_CAPITAL_SOURCES", "0x0000000000000000000000000000000000000000,bob"},
		{"DRIZZLE_TREASURY_TLS_CERT", ""},
		{"DRIZZLE_TREASURY_TLS_KEY", ""},
		{"DRIZZLE_TREASURY_TLS_CA", ""},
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

// The crash point is a test hook: off unless set, only after_submit is known, and it needs a marker so it fires once.
func TestLoad_CrashPoint_DefaultOffUnknownRefused(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CrashPoint != "" || cfg.CrashMarker != "" {
		t.Fatalf("crash point %q marker %q, want both off by default", cfg.CrashPoint, cfg.CrashMarker)
	}

	t.Setenv("DRIZZLE_TREASURY_CRASH_POINT", "after_submit")
	if _, err := Load(); err == nil {
		t.Fatal("after_submit without a marker was accepted")
	}
	t.Setenv("DRIZZLE_TREASURY_CRASH_MARKER", "/tmp/crashed")
	if cfg, err = Load(); err != nil || cfg.CrashPoint != "after_submit" || cfg.CrashMarker != "/tmp/crashed" {
		t.Fatalf("cfg %q %q err %v, want after_submit and the marker", cfg.CrashPoint, cfg.CrashMarker, err)
	}

	t.Setenv("DRIZZLE_TREASURY_CRASH_POINT", "before_sign")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown crash point was accepted")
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

// Retention defaults to ADR 0114's windows; a zero or malformed value is refused.
func TestLoad_PruneRetention(t *testing.T) {
	clearEnv(t)
	t.Setenv("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PruneOutboxAfter != 168*time.Hour {
		t.Errorf("PruneOutboxAfter = %v, want 168h", cfg.PruneOutboxAfter)
	}
	t.Setenv("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER", "48h")
	if cfg, err := Load(); err != nil || cfg.PruneOutboxAfter != 48*time.Hour {
		t.Errorf("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER=48h: %v, %v", cfg.PruneOutboxAfter, err)
	}
	for _, bad := range []string{"0s", "168"} {
		t.Setenv("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER=%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_TREASURY_PRUNE_OUTBOX_AFTER", "")
}
