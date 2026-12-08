//go:build integration

package metrics_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/metrics"
)

const (
	metricsRoleScript = "../../../../deploy/compose/postgres/init/12-metrics-role.sh"
	metricsRole       = "drizzle_metrics"
	metricsRolePW     = "metrics-test-pw"
)

// TestSlotLag_ReadsWithMetricsRoleOnly runs the Compose init script on a fresh Postgres, then proves the role it creates
// reads the replication slots and can neither touch a table nor control a slot.
func TestSlotLag_ReadsWithMetricsRoleOnly(t *testing.T) {
	ctx := context.Background()
	ctr, owner, err := pgtest.Start(ctx, "postgres", tcpostgres.WithInitScripts(metricsRoleScript),
		testcontainers.WithEnv(map[string]string{"DRIZZLE_RECON_METRICS_PG_PASSWORD": metricsRolePW}))
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	if err != nil {
		t.Fatal(err)
	}
	admin := open(t, owner)
	var elevated bool
	var memberOf []string
	if err := admin.QueryRow(ctx, `select rolsuper or rolcreaterole or rolcreatedb or rolreplication or rolbypassrls,
		array(select b.rolname::text from pg_auth_members m join pg_roles b on b.oid = m.roleid where m.member = r.oid)
		from pg_roles r where rolname = $1`, metricsRole).Scan(&elevated, &memberOf); err != nil {
		t.Fatal(err)
	}
	if elevated || !slices.Equal(memberOf, []string{"pg_monitor"}) {
		t.Fatalf("%s: elevated %v, member of %v; want no attribute and pg_monitor only", metricsRole, elevated, memberOf)
	}
	for _, sql := range []string{
		`select pg_create_physical_replication_slot('held', true)`,
		`create table books (id int)`,
		`insert into books select generate_series(1, 10000)`,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	ro := owner
	ro.User, ro.Password = metricsRole, metricsRolePW
	metricsPool := open(t, ro)
	slots, err := metrics.NewSlotStore(metricsPool).ReplicationSlots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(slots) != 1 || slots[0].Name != "held" || slots[0].LagBytes <= 0 || slots[0].Active {
		t.Fatalf("slots = %+v, want slot held, inactive, holding back the WAL the inserts wrote", slots)
	}

	for _, sql := range []string{
		`select count(*) from books`,
		`insert into books values (1)`,
		`update books set id = 2`,
		`delete from books`,
		`create table mine (id int)`,
		`select pg_drop_replication_slot('held')`,
		`select pg_create_physical_replication_slot('another')`,
	} {
		_, err := metricsPool.Exec(ctx, sql)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s as %s: err %v, want insufficient_privilege (42501)", sql, metricsRole, err)
		}
	}
}

func open(t *testing.T, c pg.Config) *pgxpool.Pool {
	t.Helper()
	pool, err := pg.NewPool(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
