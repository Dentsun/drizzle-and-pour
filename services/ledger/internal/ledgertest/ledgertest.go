// Package ledgertest is the ledger's test harness over platform/pgtest: one Postgres container per test binary and
// a migrated ledger database per test, with a pool as the table owner (for raw-SQL proofs) and one as ledger_app.
package ledgertest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/db/migrations"
)

// poolSize is fixed because pgx defaults to max(4, NumCPU): tests that queue every caller on one lock at once
// would pass on a many-core laptop and never queue on a 4-vCPU CI runner.
const poolSize = 16

var cfg = pgtest.Config{AppRole: "ledger_app", Migrations: migrations.FS, OwnerConns: poolSize}

// Main starts Postgres, creates the ledger_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// TB is the part of testing.TB the assertions use, so a property-test runner can pass its own T.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
	Fatal(args ...any)
}

// DB is one test database. Owner is the superuser that ran the migrations; App connects as ledger_app,
// the role the service uses. Both pools close with the test.
type DB struct {
	*pgtest.DB
	App *pgxpool.Pool
}

// NewEmpty creates an empty database with both pools and no migration applied.
func NewEmpty(t *testing.T) *DB {
	t.Helper()
	d := pgtest.NewEmpty(t)
	return &DB{DB: d, App: d.AppPool(poolSize)}
}

// New creates a database and applies every ledger migration.
func New(t *testing.T) *DB {
	t.Helper()
	d := NewEmpty(t)
	d.Up()
	return d
}

// Provision creates the ledger_app role and applies every migration on a database another harness started, as its
// owner. AppConfig then says how the service connects.
func Provision(ctx context.Context, owner *pgxpool.Pool) error { return cfg.Provision(ctx, owner) }

// AppConfig is owner's connection config with the ledger_app login.
func AppConfig(owner pg.Config) pg.Config { return cfg.AppConfig(owner) }

// TrialBalance returns the summed posted balances of debit-normal (asset, expense) and credit-normal
// accounts. They are equal whenever the books balance.
func (d *DB) TrialBalance(ctx context.Context) (debitNormal, creditNormal int64, err error) {
	err = d.Owner.QueryRow(ctx, `
		select coalesce(sum(b.posted_minor) filter (where a.kind in ('asset', 'expense')), 0)::bigint,
		       coalesce(sum(b.posted_minor) filter (where a.kind not in ('asset', 'expense')), 0)::bigint
		  from balances b join accounts a on a.id = b.account_id`).Scan(&debitNormal, &creditNormal)
	return debitNormal, creditNormal, err
}

// AssertHeldMatchesActiveHolds fails the test unless, for every account, balances.held_minor equals the sum of
// its active holds' held_minor (INV-4 and INV-6 bookkeeping), and no hold that left active still holds funds.
// It reads committed rows on its own connection, so call it after the calls under test have returned.
func (d *DB) AssertHeldMatchesActiveHolds(t TB) {
	t.Helper()
	ctx := context.Background()
	rows, err := d.Owner.Query(ctx, `
		select a.code, b.held_minor, coalesce(sum(h.held_minor) filter (where h.status = 'active'), 0)::bigint
		  from balances b join accounts a on a.id = b.account_id
		  left join holds h on h.account_id = a.id
		 group by a.code, b.held_minor
		having b.held_minor <> coalesce(sum(h.held_minor) filter (where h.status = 'active'), 0)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var code string
		var held, active int64
		if err := rows.Scan(&code, &held, &active); err != nil {
			t.Fatal(err)
		}
		t.Errorf("account %s: balances.held_minor = %d, sum of active holds = %d", code, held, active)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var stale int
	err = d.Owner.QueryRow(ctx, `select count(*) from holds where status <> 'active' and held_minor <> 0`).Scan(&stale)
	if err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Errorf("%d holds are no longer active but still hold funds", stale)
	}
}
