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

func TestStore_CountsClearingRecordsByMatchKindForOneDate(t *testing.T) {
	d := pourtest.New(t)
	store := metrics.NewStore(d.AppPool(2))
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)

	file := func(date string) string {
		var id string
		if err := d.Owner.QueryRow(ctx,
			`insert into clearing_files (business_date, sha256, status, created_at, updated_at) values ($1::text::date, 'sha-' || $1::text, 'validated', $2, $2) returning id::text`,
			date, now).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	record := func(fileID string, seq int, status string, matchKind *string) {
		if _, err := d.Owner.Exec(ctx,
			`insert into clearing_records (file_id, seq, lifecycle_id, kind, pan_hmac, amount_minor, currency, interchange_minor, final, mcc, merchant, status, match_kind, created_at, updated_at)
			 values ($1, $2::int, 'lc-' || $2::int::text, 'purchase', '\x00', 100, 'USD', 1, true, '5411', 'm', $3, $4, $5, $5)`,
			fileID, seq, status, matchKind, now); err != nil {
			t.Fatal(err)
		}
	}
	kind := func(k string) *string { return &k }

	today, yesterday := file("2026-12-06"), file("2026-12-05")
	record(today, 1, "posted", kind("matched"))
	record(today, 2, "posted", kind("matched"))
	record(today, 3, "posted", kind("late"))
	record(today, 4, "posted", kind("force_post"))
	record(today, 5, "pending", nil)
	record(today, 6, "unknown_card", nil)
	record(yesterday, 1, "posted", kind("late"))

	got, err := store.ClearingByMatchKind(ctx, "2026-12-06")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"matched": 2, "late": 1, "force_post": 1, "none": 2}
	if len(got) != len(want) {
		t.Fatalf("counts = %v, want %v (another date's records are not counted)", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("counts = %v, want %v", got, want)
		}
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
