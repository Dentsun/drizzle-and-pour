package config_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/config"
)

// required sets the variables that have no default.
func required(t *testing.T) {
	t.Setenv("DRIZZLE_HSM_PIN", "1234")
	t.Setenv("DRIZZLE_SIGNER_TLS_CERT", "/certs/signer.pem")
	t.Setenv("DRIZZLE_SIGNER_TLS_KEY", "/certs/signer-key.pem")
	t.Setenv("DRIZZLE_SIGNER_TLS_CLIENT_CA", "/certs/ca.pem")
}

func TestLoad_Defaults(t *testing.T) {
	required(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9141" || cfg.PG.User != "signer_app" || cfg.PG.Database != "signer" {
		t.Errorf("addr %s, pg %s@%s", cfg.Addr, cfg.PG.User, cfg.PG.Database)
	}
	d := cfg.Policy.Domain
	if d.Name != "USDC" || d.Version != "2" || d.ChainID != 31337 || d.Token != common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3") {
		t.Errorf("domain = %+v", d)
	}
	if len(cfg.Policy.Recipients) != 1 || !cfg.Policy.Recipients[common.HexToAddress("0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65")] {
		t.Errorf("recipients = %v", cfg.Policy.Recipients)
	}
	if cfg.Policy.CapBase != 10_000_000*10_000 {
		t.Errorf("cap = %d base units", cfg.Policy.CapBase)
	}
	if cfg.HSM.Token != "drizzle" || cfg.HSM.PIN != "1234" || cfg.HSM.Lib == "" {
		t.Errorf("hsm = %s %s", cfg.HSM.Lib, cfg.HSM.Token)
	}
	if cfg.TLS != (config.TLS{Cert: "/certs/signer.pem", Key: "/certs/signer-key.pem", ClientCA: "/certs/ca.pem"}) {
		t.Errorf("tls = %+v", cfg.TLS)
	}
}

func TestLoad_Overrides(t *testing.T) {
	required(t)
	t.Setenv("DRIZZLE_CHAIN_ID", "84532")
	t.Setenv("DRIZZLE_SIGNER_ALLOWED_RECIPIENTS", "0x0000000000000000000000000000000000000001, 0x0000000000000000000000000000000000000002")
	t.Setenv("DRIZZLE_SIGNER_CAP_MINOR", "500")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Policy.Domain.ChainID != 84532 || len(cfg.Policy.Recipients) != 2 || cfg.Policy.CapBase != 5_000_000 {
		t.Errorf("chain %d, recipients %v, cap %d", cfg.Policy.Domain.ChainID, cfg.Policy.Recipients, cfg.Policy.CapBase)
	}
}

func TestLoad_RejectsBadValues(t *testing.T) {
	cases := map[string][2]string{
		"no pin":             {"DRIZZLE_HSM_PIN", ""},
		"no tls cert":        {"DRIZZLE_SIGNER_TLS_CERT", ""},
		"no tls key":         {"DRIZZLE_SIGNER_TLS_KEY", ""},
		"no client ca":       {"DRIZZLE_SIGNER_TLS_CLIENT_CA", ""},
		"chain id":           {"DRIZZLE_CHAIN_ID", "0"},
		"token":              {"DRIZZLE_USDC_ADDRESS", "0x1234"},
		"recipient":          {"DRIZZLE_SIGNER_ALLOWED_RECIPIENTS", "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65,nope"},
		"cap not a number":   {"DRIZZLE_SIGNER_CAP_MINOR", "1e6"},
		"cap zero":           {"DRIZZLE_SIGNER_CAP_MINOR", "0"},
		"cap overflows base": {"DRIZZLE_SIGNER_CAP_MINOR", "922337203685478"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			required(t)
			t.Setenv(kv[0], kv[1])
			if _, err := config.Load(); err == nil {
				t.Fatalf("%s=%q loaded", kv[0], kv[1])
			}
		})
	}
}
