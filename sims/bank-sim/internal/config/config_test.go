package config

import "testing"

const goodKey = "test-webhook-hmac-not-a-real-one"

func clearEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"DRIZZLE_BANK_SIM_ADDR", "DRIZZLE_BANK_SIM_PG_USER", "DRIZZLE_BANK_SIM_PG_PASSWORD", "DRIZZLE_BANK_SIM_PG_DATABASE",
		"DRIZZLE_BANK_SIM_WEBHOOK_URL", "DRIZZLE_BANK_SIM_WEBHOOK_SECRET",
	} {
		t.Setenv(v, "")
	}
}

func TestConfig_BankSimRequiresWebhookSecret(t *testing.T) {
	clearEnv(t)
	if _, err := Load(); err == nil {
		t.Fatal("an unset webhook secret was accepted")
	}
	t.Setenv("DRIZZLE_BANK_SIM_WEBHOOK_SECRET", "short")
	if _, err := Load(); err == nil {
		t.Fatal("a short webhook secret was accepted")
	}
}

func TestConfig_BankSimOwnsItsDatabaseAndRole(t *testing.T) {
	clearEnv(t)
	t.Setenv("DRIZZLE_BANK_SIM_WEBHOOK_SECRET", goodKey)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:9161" || cfg.PG.User != "bank_sim_app" || cfg.PG.Password != "bank_sim_app" || cfg.PG.Database != "bank_sim" ||
		cfg.WebhookURL != "http://127.0.0.1:8090/v1/webhooks/bank" || cfg.WebhookSecret != goodKey {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestConfig_BankSimRefusesABadWebhookURL(t *testing.T) {
	clearEnv(t)
	t.Setenv("DRIZZLE_BANK_SIM_WEBHOOK_SECRET", goodKey)
	for _, bad := range []string{"accounts-api:8090", "ftp://accounts-api/v1/webhooks/bank", "http://"} {
		t.Setenv("DRIZZLE_BANK_SIM_WEBHOOK_URL", bad)
		if _, err := Load(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	t.Setenv("DRIZZLE_BANK_SIM_WEBHOOK_URL", "http://accounts-api:8090/v1/webhooks/bank")
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}
