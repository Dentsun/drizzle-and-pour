// Package policytest is the policy service's test harness over platform/pgtest: one Postgres container per test
// binary and a migrated policy database per test, with a pool as the table owner (for raw-SQL proofs) and pools as
// policy_app.
package policytest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/db/migrations"
)

var cfg = pgtest.Config{AppRole: "policy_app", Migrations: migrations.FS}

// Main starts Postgres, creates the policy_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(policytest.Main(m)) }.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as policy_app, the role the service uses.
type DB struct {
	*pgtest.DB

	t *testing.T
}

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return &DB{DB: pgtest.New(t), t: t}
}

// Provision creates the policy_app role and applies every migration on a database another harness started (the
// outbox stack's), as its owner. AppConfig then says how the service connects.
func Provision(ctx context.Context, owner *pgxpool.Pool) error { return cfg.Provision(ctx, owner) }

// AppConfig is owner's connection config with the policy_app login.
func AppConfig(owner pg.Config) pg.Config { return cfg.AppConfig(owner) }
