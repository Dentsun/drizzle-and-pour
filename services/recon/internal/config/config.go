// Package config reads recon's DRIZZLE_ environment variables.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// Config is recon's runtime configuration.
type Config struct {
	// PG connects as the recon_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_RECON_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// MetricsPG reads the replication slots as drizzle_metrics, a login with pg_monitor and no table grant, at the same
	// host and port (DRIZZLE_RECON_METRICS_PG_USER, _PASSWORD, _DATABASE; default database ledger).
	MetricsPG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_RECON_ADDR, default 127.0.0.1:9151).
	Addr string
	// Brokers are the Kafka bootstrap servers (DRIZZLE_KAFKA_BROKERS, comma separated, default localhost:19092).
	Brokers []string
	// LedgerTarget is the ledger's gRPC address (DRIZZLE_LEDGER_TARGET, default localhost:9101).
	LedgerTarget string
	// PourTarget is pour's gRPC address (DRIZZLE_POUR_TARGET, default localhost:9121).
	PourTarget string
	// TreasuryTarget is treasury's gRPC address, recon's only view of the chain (DRIZZLE_TREASURY_TARGET, default
	// localhost:9131).
	TreasuryTarget string
	// NetworkSimURL is where the settlement advice is read (DRIZZLE_NETWORK_SIM_URL, default http://127.0.0.1:8091).
	NetworkSimURL string
	// BankSimURL is where the bank's statement is read (DRIZZLE_RECON_BANK_SIM_TARGET). Empty, the default, runs
	// without the bank leg.
	BankSimURL string
	// OpsAuth is the basic auth recon's gRPC requires and its calls to pour send (DRIZZLE_OPS_USER, DRIZZLE_OPS_PASSWORD;
	// off when unset, unless DRIZZLE_OPS_AUTH_REQUIRED=1 makes that an error).
	OpsAuth opsauth.Config
	// PruneOutboxAfter and PruneInboxAfter are how long outbox and inbox rows are kept before the daily prune deletes
	// them (DRIZZLE_RECON_PRUNE_OUTBOX_AFTER and DRIZZLE_RECON_PRUNE_INBOX_AFTER, Go durations, defaults 168h and 336h).
	PruneOutboxAfter, PruneInboxAfter time.Duration
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_RECON_PG_USER", "recon_app")
	pgCfg.Password = env("DRIZZLE_RECON_PG_PASSWORD", "recon_app")
	pgCfg.Database = env("DRIZZLE_RECON_PG_DATABASE", "recon")
	metricsPG := pgCfg
	metricsPG.User = env("DRIZZLE_RECON_METRICS_PG_USER", "drizzle_metrics")
	metricsPG.Password = env("DRIZZLE_RECON_METRICS_PG_PASSWORD", "drizzle_metrics")
	metricsPG.Database = env("DRIZZLE_RECON_METRICS_PG_DATABASE", "ledger")
	opsAuth, err := opsauth.FromEnv()
	if err != nil {
		return Config{}, err
	}
	pruneOutbox, err := prune.After("DRIZZLE_RECON_PRUNE_OUTBOX_AFTER", prune.OutboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	pruneInbox, err := prune.After("DRIZZLE_RECON_PRUNE_INBOX_AFTER", prune.InboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Config{
		PG:               pgCfg,
		MetricsPG:        metricsPG,
		PruneOutboxAfter: pruneOutbox,
		PruneInboxAfter:  pruneInbox,
		OpsAuth:          opsAuth,
		Addr:             env("DRIZZLE_RECON_ADDR", "127.0.0.1:9151"),
		Brokers:          strings.FieldsFunc(env("DRIZZLE_KAFKA_BROKERS", "localhost:19092"), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }),
		LedgerTarget:     env("DRIZZLE_LEDGER_TARGET", "localhost:9101"),
		PourTarget:       env("DRIZZLE_POUR_TARGET", "localhost:9121"),
		TreasuryTarget:   env("DRIZZLE_TREASURY_TARGET", "localhost:9131"),
		NetworkSimURL:    env("DRIZZLE_NETWORK_SIM_URL", "http://127.0.0.1:8091"),
		BankSimURL:       os.Getenv("DRIZZLE_RECON_BANK_SIM_TARGET"),
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
