// Package config reads network-sim's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Config is network-sim's runtime configuration.
type Config struct {
	// PG connects as the network_sim_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password
	// and database come only from DRIZZLE_NETWORK_SIM_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the HTTP listen address of the control API (DRIZZLE_NETWORK_SIM_ADDR, default 127.0.0.1:8091).
	Addr string
	// CardAuthAddr is where the ISO 8583 messages go (DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR, default 127.0.0.1:8583).
	CardAuthAddr string
	// AcquirerID is DE32, 1 to 11 digits (DRIZZLE_NETWORK_SIM_ACQUIRER_ID, default 100001).
	AcquirerID string
	// ReplyTimeout is how long the simulator waits for a 0110 before it counts a timeout
	// (DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT, default 2s).
	ReplyTimeout time.Duration
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_NETWORK_SIM_PG_USER", "network_sim_app")
	pgCfg.Password = env("DRIZZLE_NETWORK_SIM_PG_PASSWORD", "network_sim_app")
	pgCfg.Database = env("DRIZZLE_NETWORK_SIM_PG_DATABASE", "network_sim")

	cfg := Config{
		PG:           pgCfg,
		Addr:         env("DRIZZLE_NETWORK_SIM_ADDR", "127.0.0.1:8091"),
		CardAuthAddr: env("DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR", "127.0.0.1:8583"),
		AcquirerID:   env("DRIZZLE_NETWORK_SIM_ACQUIRER_ID", "100001"),
	}
	if n := len(cfg.AcquirerID); n < 1 || n > 11 || strings.Trim(cfg.AcquirerID, "0123456789") != "" {
		return Config{}, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_ACQUIRER_ID must be 1 to 11 digits, got %q", cfg.AcquirerID)
	}
	cfg.ReplyTimeout, err = time.ParseDuration(env("DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT", "2s"))
	if err != nil || cfg.ReplyTimeout <= 0 {
		return Config{}, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT must be a positive duration such as 2s, got %q", os.Getenv("DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT"))
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
