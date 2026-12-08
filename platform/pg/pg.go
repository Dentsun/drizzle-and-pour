// Package pg opens and checks the Postgres connection pool every service uses.
package pg

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// healthTimeout bounds Healthy so a dead server cannot stall a readiness probe.
const healthTimeout = 2 * time.Second

// Config is the connection target. Defaults match deploy/compose/compose.postgres.yml.
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	Database string
}

// LoadConfig reads DRIZZLE_PG_HOST, _PORT, _USER, _PASSWORD and _DATABASE; empty or unset means the default.
func LoadConfig() (Config, error) {
	c := Config{
		Host:     env("DRIZZLE_PG_HOST", "localhost"),
		User:     env("DRIZZLE_PG_USER", "drizzle"),
		Password: env("DRIZZLE_PG_PASSWORD", "drizzle"),
		Database: env("DRIZZLE_PG_DATABASE", "postgres"),
	}
	port, err := strconv.Atoi(env("DRIZZLE_PG_PORT", "5432"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, fmt.Errorf("pg: DRIZZLE_PG_PORT must be 1-65535, got %q", os.Getenv("DRIZZLE_PG_PORT"))
	}
	c.Port = port
	return c, nil
}

// String redacts the password so logging a Config never leaks it.
func (c Config) String() string {
	return fmt.Sprintf("pg.Config{host=%s port=%d user=%s database=%s password=<redacted>}", c.Host, c.Port, c.User, c.Database)
}

// GoString makes %#v redact the password too.
func (c Config) GoString() string { return c.String() }

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// DSN returns a postgres:// URL with the credentials escaped.
func (c Config) DSN() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
		Path:   "/" + c.Database,
	}
	return u.String()
}

// NewPool builds a pool for c. It does not connect until first use; call Healthy to check. Under a recording span,
// each connection acquire and each statement gets a child span (see statementTracer).
func NewPool(ctx context.Context, c Config) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(c.DSN())
	if err != nil {
		return nil, fmt.Errorf("pg: new pool: %w", err)
	}
	cfg.ConnConfig.Tracer = newStatementTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("pg: new pool: %w", err)
	}
	return pool, nil
}

// Healthy pings the server and returns an error if it does not answer within two seconds.
func Healthy(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("pg: not healthy: nil pool")
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("pg: not healthy: %w", err)
	}
	return nil
}
