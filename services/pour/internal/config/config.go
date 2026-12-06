// Package config reads pour's DRIZZLE_ environment variables.
package config

import (
	"os"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Config is pour's runtime configuration.
type Config struct {
	// PG connects as the pour_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_POUR_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_POUR_ADDR, default 127.0.0.1:9121).
	Addr string
	// PANKey keys the HMAC that replaces each card number of a clearing file (DRIZZLE_PAN_HMAC_KEY, required, at least
	// 32 bytes, used as they are).
	PANKey []byte
	// TemporalTarget is the Temporal frontend (DRIZZLE_TEMPORAL_TARGET, default localhost:7233).
	TemporalTarget string
	// NetworkSimURL is where the clearing files are fetched (DRIZZLE_NETWORK_SIM_URL, default http://127.0.0.1:8091).
	NetworkSimURL string
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_POUR_PG_USER", "pour_app")
	pgCfg.Password = env("DRIZZLE_POUR_PG_PASSWORD", "pour_app")
	pgCfg.Database = env("DRIZZLE_POUR_PG_DATABASE", "pour")

	key, err := pan.KeyFromEnv()
	if err != nil {
		return Config{}, err
	}
	return Config{
		PG: pgCfg, PANKey: key,
		Addr:           env("DRIZZLE_POUR_ADDR", "127.0.0.1:9121"),
		TemporalTarget: env("DRIZZLE_TEMPORAL_TARGET", "localhost:7233"),
		NetworkSimURL:  env("DRIZZLE_NETWORK_SIM_URL", "http://127.0.0.1:8091"),
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
