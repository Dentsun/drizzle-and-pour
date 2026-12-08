//go:build integration

package outbox_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"

	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

// The cut-off is far in the past, so it never depends on the database's clock.
var cutoff = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// startPostgres runs Postgres alone, with the outbox schema and a log of how many rows each delete statement removed.
func startPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	ctr, cfg, err := pgtest.Start(ctx, "outbox")
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, schema+`
create table deletes (n bigserial primary key, rows bigint not null);
create function log_deletes() returns trigger language plpgsql as $$
begin insert into deletes (rows) select count(*) from gone; return null; end $$;
create trigger log_deletes after delete on outbox referencing old table as gone for each statement execute function log_deletes();`); err != nil {
		t.Fatal(err)
	}
	return pool
}

func insertAt(t *testing.T, pool *pgxpool.Pool, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(context.Background(),
		`insert into outbox (id, aggregate_type, aggregate_id, event_type, payload, created_at) values ($1, 'account', 'a', 'account.created', 'x', $2)`,
		id, at); err != nil {
		t.Fatal(err)
	}
	return id
}

func remaining(t *testing.T, pool *pgxpool.Pool) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(), `select id from outbox order by id`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestPrune_KeepsRowsInsideTheWindow(t *testing.T) {
	pool := startPostgres(t)
	older := insertAt(t, pool, cutoff.Add(-time.Microsecond))
	atCutoff := insertAt(t, pool, cutoff)
	newer := insertAt(t, pool, cutoff.Add(time.Microsecond))

	n, err := outbox.Prune(context.Background(), pool, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := remaining(t, pool), []uuid.UUID{atCutoff, newer}; n != 1 || !slices.Equal(got, want) {
		t.Fatalf("deleted %d, kept %v; want 1 deleted (%s) and %v kept", n, got, older, want)
	}
}

func TestPrune_DeletesOlderRowsInBatches(t *testing.T) {
	pool := startPostgres(t)
	for i := range 25 {
		insertAt(t, pool, cutoff.Add(-time.Duration(i+1)*time.Hour))
	}
	kept := insertAt(t, pool, cutoff.Add(time.Hour))

	n, err := outbox.Prune(context.Background(), pool, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := remaining(t, pool); n != 25 || !slices.Equal(got, []uuid.UUID{kept}) {
		t.Fatalf("deleted %d, kept %v; want 25 deleted and only %s kept", n, got, kept)
	}
	rows, err := pool.Query(context.Background(), `select rows from deletes order by n`)
	if err != nil {
		t.Fatal(err)
	}
	perStatement, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{10, 10, 5}; !slices.Equal(perStatement, want) {
		t.Fatalf("rows per delete statement = %v, want %v", perStatement, want)
	}
}
