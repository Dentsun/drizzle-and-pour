// Package pgtest starts Postgres for tests. Start runs a container, and Main, New and DB give every test of a
// service its own migrated database, with a pool as the table owner (for raw-SQL proofs) and pools as the
// service's app role. Each service's *test package holds only a Config and what is specific to that service.
package pgtest

import (
	"context"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Image is the only place a test names the Postgres image. Keep it equal to deploy/compose/compose.postgres.yml.
const Image = "postgres:18.7-trixie"

const (
	ownerUser   = "drizzle"
	ownerSecret = "drizzle"
	// defaultOwnerConns is the owner pool size when Config.OwnerConns is 0.
	defaultOwnerConns = 4
)

// Start runs Postgres with database as its first database and returns the owner's connection config. The container
// is returned even with an error so the caller can still stop it.
func Start(ctx context.Context, database string, opts ...testcontainers.ContainerCustomizer) (*tcpostgres.PostgresContainer, pg.Config, error) {
	all := append([]testcontainers.ContainerCustomizer{
		tcpostgres.WithUsername(ownerUser),
		tcpostgres.WithPassword(ownerSecret),
		tcpostgres.WithDatabase(database),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60 * time.Second)),
	}, opts...)
	ctr, err := tcpostgres.Run(ctx, Image, all...)
	if err != nil {
		return ctr, pg.Config{}, fmt.Errorf("start postgres: %w", err)
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		return ctr, pg.Config{}, err
	}
	mapped, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return ctr, pg.Config{}, err
	}
	port, err := strconv.Atoi(mapped.Port())
	if err != nil {
		return ctr, pg.Config{}, err
	}
	return ctr, pg.Config{Host: host, Port: port, User: ownerUser, Password: ownerSecret, Database: database}, nil
}

// Config is what differs between services.
type Config struct {
	// AppRole is the login the service connects as. Its password is the same string.
	AppRole    string
	Migrations fs.FS
	// OwnerConns sizes the owner pool; 0 means 4.
	OwnerConns int32
}

func (c Config) createRole(ctx context.Context, owner *pgxpool.Pool) error {
	_, err := owner.Exec(ctx, fmt.Sprintf("create role %s login password '%s'", c.AppRole, c.AppRole))
	return err
}

func (c Config) migrate(owner *pgxpool.Pool, run func(*goose.Provider) error) error {
	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, c.Migrations)
	if err != nil {
		return err
	}
	return run(p)
}

// Provision creates the app role and applies every migration on a database another harness started (the outbox
// stack's), as its owner. AppConfig then says how the service connects.
func (c Config) Provision(ctx context.Context, owner *pgxpool.Pool) error {
	if err := c.createRole(ctx, owner); err != nil {
		return err
	}
	return c.migrate(owner, func(p *goose.Provider) error { _, err := p.Up(ctx); return err })
}

// AppConfig is owner's connection config with the app login.
func (c Config) AppConfig(owner pg.Config) pg.Config {
	owner.User, owner.Password = c.AppRole, c.AppRole
	return owner
}

// One test binary runs one service's tests, so one container and one Config are shared by all of them.
var shared struct {
	cfg   Config
	conn  pg.Config
	admin *pgxpool.Pool
}

// Main starts Postgres, creates the app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, cfg)) }, usually through the service's wrapper.
func Main(m *testing.M, c Config) int {
	ctx := context.Background()
	ctr, conn, err := Start(ctx, "postgres")
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()
	if err != nil {
		fmt.Printf("pgtest %s: %v\n", c.AppRole, err)
		return 1
	}
	admin, err := pg.NewPool(ctx, conn)
	if err != nil {
		fmt.Printf("pgtest %s: %v\n", c.AppRole, err)
		return 1
	}
	defer admin.Close()
	// The migrations' grants need this role, as in Compose.
	if err := c.createRole(ctx, admin); err != nil {
		fmt.Printf("pgtest %s: %v\n", c.AppRole, err)
		return 1
	}
	shared.cfg, shared.conn, shared.admin = c, conn, admin
	return m.Run()
}

// DB is one test database. Owner is the superuser that ran the migrations; AppPool opens pools as the service's
// app role. Every pool closes with the test.
type DB struct {
	Name  string
	Owner *pgxpool.Pool

	t *testing.T
}

// NewEmpty creates an empty database and opens the owner pool. No migration is applied.
func NewEmpty(t *testing.T) *DB {
	t.Helper()
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := shared.admin.Exec(context.Background(), "create database "+name); err != nil {
		t.Fatal(err)
	}
	d := &DB{Name: name, t: t}
	t.Cleanup(func() {
		_, _ = shared.admin.Exec(context.Background(), "drop database "+name+" with (force)")
	})
	conns := shared.cfg.OwnerConns
	if conns == 0 {
		conns = defaultOwnerConns
	}
	d.Owner = d.Pool(ownerUser, ownerSecret, conns)
	return d
}

// New creates a database and applies every migration.
func New(t *testing.T) *DB {
	t.Helper()
	d := NewEmpty(t)
	d.Up()
	return d
}

// Pool opens a pool of at most maxConns connections as user, closed with the test. A small pool shows a handler
// that takes a second connection inside a transaction.
func (d *DB) Pool(user, password string, maxConns int32) *pgxpool.Pool {
	d.t.Helper()
	return d.pool(user, password, maxConns, nil)
}

func (d *DB) pool(user, password string, maxConns int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	d.t.Helper()
	cfg, err := pgxpool.ParseConfig(pg.Config{Host: shared.conn.Host, Port: shared.conn.Port, User: user, Password: password, Database: d.Name}.DSN())
	if err != nil {
		d.t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.Tracer = tracer
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { closeWithin(p, poolCloseWait) })
	return p
}

// poolCloseWait bounds how long a test waits for a pool's connections to come back. A deadlocked request never returns
// its connection, so an unbounded Close would hang the test that reports the deadlock.
const poolCloseWait = 10 * time.Second

func closeWithin(p *pgxpool.Pool, wait time.Duration) {
	closed := make(chan struct{})
	go func() {
		p.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(wait):
	}
}

// AppPool opens a pool as the app role.
func (d *DB) AppPool(maxConns int32) *pgxpool.Pool {
	d.t.Helper()
	return d.Pool(shared.cfg.AppRole, shared.cfg.AppRole, maxConns)
}

// TracedAppPool is AppPool with tracer on every connection, a *Statements for instance.
func (d *DB) TracedAppPool(maxConns int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	d.t.Helper()
	return d.pool(shared.cfg.AppRole, shared.cfg.AppRole, maxConns, tracer)
}

// AppDeletes lists, sorted, the tables in the public schema the app role may delete rows from.
func (d *DB) AppDeletes() []string {
	d.t.Helper()
	rows, err := d.Owner.Query(context.Background(),
		`select c.relname::text from pg_class c join pg_namespace n on n.oid = c.relnamespace
		 where n.nspname = 'public' and c.relkind in ('r', 'p') and has_table_privilege($1, c.oid, 'DELETE')
		 order by 1`, shared.cfg.AppRole)
	if err != nil {
		d.t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		d.t.Fatal(err)
	}
	return tables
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
	return shared.cfg.migrate(d.Owner, func(p *goose.Provider) error { _, err := p.Up(context.Background()); return err })
}

// Down rolls every migration back, leaving an empty database.
func (d *DB) Down() {
	d.t.Helper()
	err := shared.cfg.migrate(d.Owner, func(p *goose.Provider) error { _, err := p.DownTo(context.Background(), 0); return err })
	if err != nil {
		d.t.Fatalf("migrate down: %v", err)
	}
}
