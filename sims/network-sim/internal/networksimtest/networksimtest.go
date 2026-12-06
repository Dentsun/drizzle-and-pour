// Package networksimtest is the network-sim test harness over platform/pgtest: one Postgres container per test
// binary and a migrated network_sim database per test, with a pool as the table owner (for raw-SQL proofs) and pools
// as network_sim_app.
package networksimtest

import (
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/db/migrations"
)

var cfg = pgtest.Config{AppRole: "network_sim_app", Migrations: migrations.FS}

// Main starts Postgres, creates the network_sim_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(networksimtest.Main(m)) }.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as network_sim_app, the role the service uses.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}
