// Package cardauthtest is the card-auth test harness over platform/pgtest: one Postgres container per test binary
// and a migrated card_auth database per test, with a pool as the table owner (for raw-SQL proofs) and pools as
// card_auth_app.
package cardauthtest

import (
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/db/migrations"
)

var cfg = pgtest.Config{AppRole: "card_auth_app", Migrations: migrations.FS}

// Main starts Postgres, creates the card_auth_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(cardauthtest.Main(m)) }.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as card_auth_app, the role the service uses.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}
