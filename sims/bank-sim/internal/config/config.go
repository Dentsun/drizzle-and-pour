// Package config reads bank-sim's DRIZZLE_ environment variables.
package config

import (
	"errors"
	"net/url"
	"os"
	"slices"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// minSecretLen keeps a placeholder like "x" from signing webhooks.
const minSecretLen = 16

// Config is bank-sim's runtime configuration.
type Config struct {
	// PG connects as the bank_sim_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_BANK_SIM_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the HTTP listen address (DRIZZLE_BANK_SIM_ADDR, default 127.0.0.1:9161).
	Addr string
	// WebhookURL is accounts-api's bank webhook (DRIZZLE_BANK_SIM_WEBHOOK_URL).
	WebhookURL string
	// WebhookSecret signs every webhook body (DRIZZLE_BANK_SIM_WEBHOOK_SECRET). It has no default.
	WebhookSecret string
}

// Load reads the configuration; empty or unset variables mean the default, except the webhook secret, which is required.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_BANK_SIM_PG_USER", "bank_sim_app")
	pgCfg.Password = env("DRIZZLE_BANK_SIM_PG_PASSWORD", "bank_sim_app")
	pgCfg.Database = env("DRIZZLE_BANK_SIM_PG_DATABASE", "bank_sim")

	cfg := Config{
		PG:            pgCfg,
		Addr:          env("DRIZZLE_BANK_SIM_ADDR", "127.0.0.1:9161"),
		WebhookURL:    env("DRIZZLE_BANK_SIM_WEBHOOK_URL", "http://127.0.0.1:8090/v1/webhooks/bank"),
		WebhookSecret: os.Getenv("DRIZZLE_BANK_SIM_WEBHOOK_SECRET"),
	}
	if u, err := url.Parse(cfg.WebhookURL); err != nil || u.Host == "" || !slices.Contains([]string{"http", "https"}, u.Scheme) {
		return Config{}, errors.New("config: DRIZZLE_BANK_SIM_WEBHOOK_URL must be an http or https URL")
	}
	if len(cfg.WebhookSecret) < minSecretLen {
		return Config{}, errors.New("config: DRIZZLE_BANK_SIM_WEBHOOK_SECRET is required and must be at least 16 characters; it is the secret accounts-api verifies the signature with")
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
