// Package cardauthtest starts one Postgres container per test binary and hands each test its own migrated card_auth
// database, with a pool as the table owner (for raw-SQL proofs) and a pool as card_auth_app.
package cardauthtest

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
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/db/migrations"
)

// Keep equal to the image in deploy/compose/compose.postgres.yml.
const image = "postgres:18.7-trixie"

const (
	ownerUser   = "drizzle"
	ownerSecret = "drizzle"
	appUser     = "card_auth_app"
	appSecret   = "card_auth_app" //nolint:gosec // a local test database password
)

var shared struct {
	host  string
	port  int
	admin *pgxpool.Pool
}

// Main starts Postgres, creates the card_auth_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(cardauthtest.Main(m)) }.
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
		fmt.Println("cardauthtest: start postgres:", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()

	host, err := ctr.Host(ctx)
	if err != nil {
		fmt.Println("cardauthtest:", err)
		return 1
	}
	mapped, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		fmt.Println("cardauthtest:", err)
		return 1
	}
	shared.host = host
	if shared.port, err = strconv.Atoi(mapped.Port()); err != nil {
		fmt.Println("cardauthtest:", err)
		return 1
	}
	shared.admin, err = pg.NewPool(ctx, pg.Config{Host: shared.host, Port: shared.port, User: ownerUser, Password: ownerSecret, Database: "postgres"})
	if err != nil {
		fmt.Println("cardauthtest:", err)
		return 1
	}
	defer shared.admin.Close()
	// The migration's grants need this role, as in Compose.
	if _, err := shared.admin.Exec(ctx, fmt.Sprintf("create role %s login password '%s'", appUser, appSecret)); err != nil {
		fmt.Println("cardauthtest:", err)
		return 1
	}
	return m.Run()
}

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as card_auth_app, the role the service uses.
type DB struct {
	Name  string
	Owner *pgxpool.Pool

	t *testing.T
}

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := shared.admin.Exec(ctx, "create database "+name); err != nil {
		t.Fatal(err)
	}
	d := &DB{Name: name, t: t}
	t.Cleanup(func() {
		_, _ = shared.admin.Exec(context.Background(), "drop database "+name+" with (force)")
	})
	d.Owner = d.Pool(ownerUser, ownerSecret, 4)
	if err := migrate(ctx, d.Owner); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	return d
}

func migrate(ctx context.Context, owner *pgxpool.Pool) error {
	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

// Provision creates the card_auth_app role and applies every migration on a database another harness started (the
// outbox stack's), as its owner. AppConfig then says how the service connects.
func Provision(ctx context.Context, owner *pgxpool.Pool) error {
	if _, err := owner.Exec(ctx, fmt.Sprintf("create role %s login password '%s'", appUser, appSecret)); err != nil {
		return err
	}
	return migrate(ctx, owner)
}

// AppConfig is owner's connection config with the card_auth_app login.
func AppConfig(owner pg.Config) pg.Config {
	owner.User, owner.Password = appUser, appSecret
	return owner
}

// Pool opens a pool of at most maxConns connections as user, closed with the test. A small pool shows a handler that
// takes a second connection inside a transaction.
func (d *DB) Pool(user, password string, maxConns int32) *pgxpool.Pool {
	d.t.Helper()
	cfg, err := pgxpool.ParseConfig(pg.Config{Host: shared.host, Port: shared.port, User: user, Password: password, Database: d.Name}.DSN())
	if err != nil {
		d.t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(p.Close)
	return p
}

// AppPool opens a card_auth_app pool of at most maxConns connections.
func (d *DB) AppPool(maxConns int32) *pgxpool.Pool { return d.Pool(appUser, appSecret, maxConns) }
