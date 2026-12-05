// Package ledgertest starts one Postgres container per test binary and hands each test its own
// migrated ledger database, with a pool as the table owner (for raw-SQL proofs) and one as ledger_app.
package ledgertest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/db/migrations"
)

// Keep equal to the image in deploy/compose/compose.postgres.yml.
const image = "postgres:18.7-trixie"

const (
	ownerUser   = "drizzle"
	ownerSecret = "drizzle"
	appUser     = "ledger_app"
	appSecret   = "ledger_app"
)

var shared struct {
	host  string
	port  int
	admin *pgxpool.Pool
}

// Main starts Postgres, creates the ledger_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }.
func Main(m *testing.M) int {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithUsername(ownerUser),
		tcpostgres.WithPassword(ownerSecret),
		tcpostgres.WithDatabase("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		fmt.Println("ledgertest: start postgres:", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()

	if err := setup(ctx, ctr); err != nil {
		fmt.Println("ledgertest:", err)
		return 1
	}
	defer shared.admin.Close()
	return m.Run()
}

func setup(ctx context.Context, ctr *tcpostgres.PostgresContainer) error {
	host, err := ctr.Host(ctx)
	if err != nil {
		return err
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return err
	}
	shared.host = host
	if shared.port, err = strconv.Atoi(port.Port()); err != nil {
		return err
	}
	shared.admin, err = pg.NewPool(ctx, pg.Config{Host: shared.host, Port: shared.port, User: ownerUser, Password: ownerSecret, Database: "postgres"})
	if err != nil {
		return err
	}
	// The migration refuses to run without this role, as in Compose.
	_, err = shared.admin.Exec(ctx, fmt.Sprintf("create role %s login password '%s'", appUser, appSecret))
	return err
}

// TB is the part of testing.TB the assertions use, so a property-test runner can pass its own T.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
	Fatal(args ...any)
}

// DB is one test database. Owner is the superuser that ran the migrations; App connects as ledger_app,
// the role the service uses. Both pools close with the test.
type DB struct {
	Name  string
	Owner *pgxpool.Pool
	App   *pgxpool.Pool

	t *testing.T
}

// NewEmpty creates an empty database with both pools and no migration applied.
func NewEmpty(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := shared.admin.Exec(ctx, "create database "+name); err != nil {
		t.Fatal(err)
	}
	d := &DB{Name: name, t: t}
	d.Owner = d.pool(ownerUser, ownerSecret)
	d.App = d.pool(appUser, appSecret)
	t.Cleanup(func() {
		d.App.Close()
		d.Owner.Close()
		_, _ = shared.admin.Exec(context.Background(), "drop database "+name+" with (force)")
	})
	return d
}

// New creates a database and applies every ledger migration.
func New(t *testing.T) *DB {
	t.Helper()
	d := NewEmpty(t)
	d.Up()
	return d
}

// poolSize is fixed because pgx defaults to max(4, NumCPU): tests that queue every caller on one lock at once
// would pass on a many-core laptop and never queue on a 4-vCPU CI runner.
const poolSize = 16

func (d *DB) pool(user, password string) *pgxpool.Pool {
	d.t.Helper()
	c := pg.Config{Host: shared.host, Port: shared.port, User: user, Password: password, Database: d.Name}
	cfg, err := pgxpool.ParseConfig(c.DSN())
	if err != nil {
		d.t.Fatal(err)
	}
	cfg.MaxConns = poolSize
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		d.t.Fatal(err)
	}
	return p
}

// Up applies every migration as the table owner.
func (d *DB) Up() {
	d.t.Helper()
	if err := d.TryUp(); err != nil {
		d.t.Fatalf("migrate up: %v", err)
	}
}

// TryUp is Up that returns the error, for tests of a failing migration.
func (d *DB) TryUp() error {
	return d.migrate(func(p *goose.Provider) error { _, err := p.Up(context.Background()); return err })
}

// Down rolls every migration back, leaving an empty database.
func (d *DB) Down() {
	d.t.Helper()
	err := d.migrate(func(p *goose.Provider) error { _, err := p.DownTo(context.Background(), 0); return err })
	if err != nil {
		d.t.Fatalf("migrate down: %v", err)
	}
}

func (d *DB) migrate(run func(*goose.Provider) error) error { return migrate(d.Owner, run) }

func migrate(owner *pgxpool.Pool, run func(*goose.Provider) error) error {
	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		return err
	}
	return run(p)
}

// Provision creates the ledger_app role and applies every migration on a database another harness started, as its
// owner. AppConfig then says how the service connects.
func Provision(ctx context.Context, owner *pgxpool.Pool) error {
	if _, err := owner.Exec(ctx, fmt.Sprintf("create role %s login password '%s'", appUser, appSecret)); err != nil {
		return err
	}
	return migrate(owner, func(p *goose.Provider) error { _, err := p.Up(ctx); return err })
}

// AppConfig is owner's connection config with the ledger_app login.
func AppConfig(owner pg.Config) pg.Config {
	owner.User, owner.Password = appUser, appSecret
	return owner
}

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
