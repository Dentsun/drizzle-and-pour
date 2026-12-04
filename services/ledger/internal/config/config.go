// Package config reads the ledger's DRIZZLE_ environment variables.
package config

import (
	"os"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Config is the ledger's runtime configuration.
type Config struct {
	// Addr is the gRPC listen address (DRIZZLE_LEDGER_ADDR, default :9101).
	Addr string
	// PG connects as the ledger_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user,
	// password and database come only from DRIZZLE_LEDGER_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	cfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.User = env("DRIZZLE_LEDGER_PG_USER", "ledger_app")
	cfg.Password = env("DRIZZLE_LEDGER_PG_PASSWORD", "ledger_app")
	cfg.Database = env("DRIZZLE_LEDGER_PG_DATABASE", "ledger")
	return Config{Addr: env("DRIZZLE_LEDGER_ADDR", ":9101"), PG: cfg}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
