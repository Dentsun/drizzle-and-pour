//go:build integration

package inbox_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
)

// now is far in the past, so the rows other tests write at the database's now() are never older than a cut-off.
var now = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// handledAt records eventID for consumer as handled at the given time.
func handledAt(t *testing.T, consumer string, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(context.Background(),
		`insert into inbox (consumer, event_id, processed_at) values ($1, $2, $3)`, consumer, id, at); err != nil {
		t.Fatal(err)
	}
	return id
}

func kept(t *testing.T, consumer string) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(), `select event_id from inbox where consumer = $1 order by event_id`, consumer)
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
	const consumer = "prune-window"
	cutoff := now.Add(-prune.InboxAfter)
	handledAt(t, consumer, cutoff.Add(-time.Microsecond))
	atCutoff := handledAt(t, consumer, cutoff)
	newer := handledAt(t, consumer, cutoff.Add(time.Microsecond))

	n, err := inbox.Prune(context.Background(), pool, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := kept(t, consumer), []uuid.UUID{atCutoff, newer}; n != 1 || !slices.Equal(got, want) {
		t.Fatalf("deleted %d, kept %v; want 1 deleted and %v kept", n, got, want)
	}
}

func TestPrune_DeletesOlderRowsInBatches(t *testing.T) {
	const consumer = "prune-batches"
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
create table deletes (n bigserial primary key, rows bigint not null);
create function log_deletes() returns trigger language plpgsql as $$
begin insert into deletes (rows) select count(*) from gone; return null; end $$;
create trigger log_deletes after delete on inbox referencing old table as gone for each statement execute function log_deletes();`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `drop trigger log_deletes on inbox; drop function log_deletes; drop table deletes`)
	})
	cutoff := now.Add(-prune.InboxAfter)
	for i := range 25 {
		handledAt(t, consumer, cutoff.Add(-time.Duration(i+1)*time.Hour))
	}
	newer := handledAt(t, consumer, cutoff.Add(time.Hour))

	n, err := inbox.Prune(ctx, pool, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := kept(t, consumer); n != 25 || !slices.Equal(got, []uuid.UUID{newer}) {
		t.Fatalf("deleted %d, kept %v; want 25 deleted and only %s kept", n, got, newer)
	}
	rows, err := pool.Query(ctx, `select rows from deletes order by n`)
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

// Regression: a prune that deleted rows still inside Kafka's redelivery window would let a redelivered event apply
// twice (INV-5). With the default retention, an event handled 13 days ago is kept and its redelivery does nothing.
func TestPrune_InboxKeepsARedeliveredEventApplyingOnce(t *testing.T) {
	ctx := context.Background()
	in := inbox.New("prune-redelivery")
	id := uuid.Must(uuid.NewV7())
	if ran, err := deliver(ctx, in, id, effect(id)); err != nil || !ran {
		t.Fatalf("first delivery: ran=%v err=%v", ran, err)
	}
	if _, err := pool.Exec(ctx, `update inbox set processed_at = $1 where consumer = 'prune-redelivery'`,
		now.Add(-13*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	if _, err := inbox.Prune(ctx, pool, now.Add(-prune.InboxAfter), 100); err != nil {
		t.Fatal(err)
	}

	ran, err := deliver(ctx, in, id, effect(id))
	if err != nil || ran {
		t.Fatalf("redelivery after the prune: ran=%v err=%v, want it skipped", ran, err)
	}
	if n := effects(t, id); n != 1 {
		t.Fatalf("%d effects, want 1", n)
	}
}
