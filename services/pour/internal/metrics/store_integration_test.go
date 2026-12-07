//go:build integration

package metrics_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/metrics"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

func TestMain(m *testing.M) { os.Exit(pourtest.Main(m)) }

func insert(t *testing.T, d *pourtest.DB, date, status string, net int64, created time.Time) {
	t.Helper()
	if _, err := d.Owner.Exec(context.Background(),
		`insert into settlement_batches (business_date, status, run_id, net_minor, created_at, updated_at) values ($1, $2, 'run', $3, $4, $4)`,
		date, status, net, created); err != nil {
		t.Fatal(err)
	}
}

func TestStore_ReadsBatchesAsTheServiceRole(t *testing.T) {
	d := pourtest.New(t)
	store := metrics.NewStore(d.AppPool(2))
	ctx := context.Background()

	if _, open, err := store.OldestUnsettled(ctx); err != nil || open {
		t.Fatalf("no batches: open %v, err %v, want a closed book", open, err)
	}

	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	insert(t, d, "2026-11-29", "settled", 500, base)
	insert(t, d, "2026-11-30", "receivable", -200, base.Add(time.Hour))
	if _, open, err := store.OldestUnsettled(ctx); err != nil || open {
		t.Fatalf("settled and receivable only: open %v, err %v, want every day final", open, err)
	}

	insert(t, d, "2026-12-01", "blocked", 0, base.Add(2*time.Hour))
	insert(t, d, "2026-12-02", "settling", 900, base.Add(3*time.Hour))
	since, open, err := store.OldestUnsettled(ctx)
	if err != nil || !open || !since.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("oldest unsettled = %v (open %v, err %v), want the blocked day's close %v", since, open, err, base.Add(2*time.Hour))
	}

	nets, err := store.RecentNets(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(nets) != 2 || nets[0] != (metrics.Net{Date: "2026-12-02", Minor: 900}) || nets[1] != (metrics.Net{Date: "2026-11-30", Minor: -200}) {
		t.Fatalf("recent nets = %+v, want the two newest dates with a computed net, newest first", nets)
	}
}
