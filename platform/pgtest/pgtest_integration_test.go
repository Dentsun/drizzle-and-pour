//go:build integration

package pgtest_test

import (
	"context"
	"os"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

var cfg = pgtest.Config{
	AppRole: "pgtest_app",
	Migrations: fstest.MapFS{"00001_things.sql": {Data: []byte(
		"-- +goose Up\ncreate table things (id int primary key);\ngrant select on things to pgtest_app;\n" +
			"-- +goose Down\ndrop table things;\n")}},
}

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, cfg)) }

func mustPool(t *testing.T, c pg.Config) *pgxpool.Pool {
	t.Helper()
	p, err := pg.NewPool(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestNew_AppRoleReadsMigratedTable(t *testing.T) {
	d := pgtest.New(t)
	var n int
	if err := d.AppPool(2).QueryRow(context.Background(), "select count(*) from things").Scan(&n); err != nil {
		t.Fatalf("app role cannot read the migrated table: %v", err)
	}
}

func TestNew_EachTestGetsItsOwnDatabase(t *testing.T) {
	a, b := pgtest.New(t), pgtest.New(t)
	if a.Name == b.Name {
		t.Fatalf("two tests share database %s", a.Name)
	}
	if _, err := a.Owner.Exec(context.Background(), "insert into things values (1)"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.Owner.QueryRow(context.Background(), "select count(*) from things").Scan(&n); err != nil || n != 0 {
		t.Fatalf("second database sees %d rows (err %v)", n, err)
	}
}

func TestDown_EmptiesTheDatabaseAndUpRestoresIt(t *testing.T) {
	d := pgtest.New(t)
	d.Down()
	if err := d.Owner.QueryRow(context.Background(), "select 1 from things").Scan(new(int)); err == nil {
		t.Fatal("table survived Down")
	}
	d.Up()
	if _, err := d.Owner.Exec(context.Background(), "select 1 from things"); err != nil {
		t.Fatalf("Up did not restore the table: %v", err)
	}
}

func TestProvisionAndAppConfig(t *testing.T) {
	ctr, conn, err := pgtest.Start(context.Background(), "provisioned")
	if ctr != nil {
		t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
	}
	if err != nil {
		t.Fatal(err)
	}
	owner := mustPool(t, conn)
	if err := cfg.Provision(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	app := mustPool(t, cfg.AppConfig(conn))
	if err := app.QueryRow(context.Background(), "select count(*) from things").Scan(new(int)); err != nil {
		t.Fatalf("provisioned app role cannot read: %v", err)
	}
}
