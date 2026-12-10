package prune

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestPrune_OnceCutsEachTableAtItsOwnWindowAndRunsOnAfterAFailure(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	var got []time.Time
	table := func(name string, after time.Duration, err error) Table {
		return Table{name: name, after: after, prune: func(_ context.Context, _ *pgxpool.Pool, before time.Time, batch int) (int64, error) {
			if batch != Batch {
				t.Errorf("%s: batch %d, want %d", name, batch, Batch)
			}
			got = append(got, before)
			return 0, err
		}}
	}

	once(context.Background(), nil, clock.NewFake(now),
		table("outbox", OutboxAfter, errors.New("boom")), table("inbox", InboxAfter, nil))

	want := []time.Time{now.Add(-168 * time.Hour), now.Add(-336 * time.Hour)}
	if len(got) != 2 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) {
		t.Fatalf("cut-offs = %v, want %v", got, want)
	}
}

func TestPrune_AfterReadsAPositiveDuration(t *testing.T) {
	const name = "DRIZZLE_TEST_PRUNE_AFTER"
	t.Setenv(name, "")
	if d, err := After(name, InboxAfter); err != nil || d != InboxAfter {
		t.Fatalf("unset: %v, %v; want the default", d, err)
	}
	t.Setenv(name, "72h")
	if d, err := After(name, InboxAfter); err != nil || d != 72*time.Hour {
		t.Fatalf("72h: %v, %v", d, err)
	}
	for _, bad := range []string{"0s", "-1h", "336", "two weeks"} {
		t.Setenv(name, bad)
		if _, err := After(name, InboxAfter); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
