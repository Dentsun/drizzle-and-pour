//go:build integration

package metrics_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/metrics"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/recontest"
)

func TestMain(m *testing.M) { os.Exit(recontest.Main(m)) }

func TestStore_ListsOnlyOpenExceptionsAsTheServiceRole(t *testing.T) {
	d := recontest.New(t)
	opened := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	for i, row := range []struct{ ty, status string }{{"bank_mismatch", "open"}, {"recon_break", "resolved"}, {"backing_shortfall", "open"}} {
		if _, err := d.Owner.Exec(context.Background(),
			`insert into exceptions (business_date, type, detail, status, opened_at) values ($1, $2, 'd', $3, $4)`,
			"2026-12-05", row.ty, row.status, opened.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := metrics.NewStore(d.AppPool(2)).OpenExceptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("open exceptions = %+v, want the two open ones", got)
	}
	types := map[string]time.Time{}
	for _, e := range got {
		if e.Count != 1 {
			t.Fatalf("open exceptions = %+v, want one of each type", got)
		}
		types[e.Type] = e.Oldest
	}
	if !types["bank_mismatch"].Equal(opened) || !types["backing_shortfall"].Equal(opened.Add(2*time.Minute)) {
		t.Fatalf("open exceptions = %v, want bank_mismatch and backing_shortfall with their open times", types)
	}
}
