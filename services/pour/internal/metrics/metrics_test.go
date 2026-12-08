package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

type fakeSource struct {
	nets      []Net
	oldest    time.Time
	hasOldest bool
	byKind    map[string]int64
	asked     *string
	err       error
}

func (f fakeSource) ClearingByMatchKind(_ context.Context, date string) (map[string]int64, error) {
	if f.asked != nil {
		*f.asked = date
	}
	return f.byKind, f.err
}

func (f fakeSource) RecentNets(context.Context, int) ([]Net, error) { return f.nets, f.err }

func (f fakeSource) OldestUnsettled(context.Context) (time.Time, bool, error) {
	return f.oldest, f.hasOldest, f.err
}

func collect(t *testing.T, src Source) map[string]metricdata.Metrics {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	if err := Register(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), src, clock.NewFake(now)); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func points(t *testing.T, ms map[string]metricdata.Metrics, name string) []metricdata.DataPoint[int64] {
	t.Helper()
	m, ok := ms[name]
	if !ok {
		return nil
	}
	return m.Data.(metricdata.Gauge[int64]).DataPoints
}

func kindPoints(t *testing.T, src Source) map[string]int64 {
	t.Helper()
	got := map[string]int64{}
	for _, dp := range points(t, collect(t, src), "drizzle_clearing_records") {
		k, _ := dp.Attributes.Value("match_kind")
		got[k.AsString()] = dp.Value
	}
	return got
}

func TestClearingGauge_OneSeriesPerMatchKind(t *testing.T) {
	var asked string
	got := kindPoints(t, fakeSource{byKind: map[string]int64{"matched": 7, "force_post": 2}, asked: &asked})
	want := map[string]int64{"matched": 7, "late": 0, "force_post": 2, "none": 0}
	if len(got) != len(want) {
		t.Fatalf("series = %v, want exactly %v: a kind with no records still reports 0, so its series never vanishes", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("series = %v, want %v", got, want)
		}
	}
	if asked != "2026-12-06" {
		t.Fatalf("counted business date %q, want the clock's date 2026-12-06", asked)
	}
}

func TestClearingGauge_ReadFailureReportsNothing(t *testing.T) {
	if got := kindPoints(t, fakeSource{err: errors.New("db down")}); len(got) != 0 {
		t.Fatalf("failed read reported %v, want nothing: zeros would say no records", got)
	}
}

func TestMetrics_SettlementPendingSeconds_ZeroWhenSettled(t *testing.T) {
	ps := points(t, collect(t, fakeSource{}), "drizzle_settlement_pending_seconds")
	if len(ps) != 1 || ps[0].Value != 0 {
		t.Fatalf("no unsettled day: %+v, want one point at 0, so the alert sees a healthy series rather than no data", ps)
	}
}

func TestMetrics_SettlementPendingSeconds_AgeOfTheOldestUnsettledDay(t *testing.T) {
	src := fakeSource{oldest: now.Add(-40 * time.Minute), hasOldest: true}
	ps := points(t, collect(t, src), "drizzle_settlement_pending_seconds")
	if len(ps) != 1 || ps[0].Value != 2400 {
		t.Fatalf("unsettled for 40 minutes: %+v, want 2400", ps)
	}
}

func TestMetrics_SettlementPendingSeconds_ReadFailureReportsNothing(t *testing.T) {
	if ps := points(t, collect(t, fakeSource{err: errors.New("db down")}), "drizzle_settlement_pending_seconds"); len(ps) != 0 {
		t.Fatalf("failed read reported %+v, want nothing: zero would say settled", ps)
	}
}

func TestMetrics_SettlementNetMinor_OnePointPerBusinessDate(t *testing.T) {
	src := fakeSource{nets: []Net{{Date: "2026-12-05", Minor: 12_345}, {Date: "2026-12-04", Minor: -700}}}
	got := map[string]int64{}
	for _, dp := range points(t, collect(t, src), "drizzle_settlement_net_minor") {
		d, _ := dp.Attributes.Value("business_date")
		got[d.AsString()] = dp.Value
	}
	if len(got) != 2 || got["2026-12-05"] != 12_345 || got["2026-12-04"] != -700 {
		t.Fatalf("net by date = %v, want 2026-12-05: 12345 and 2026-12-04: -700", got)
	}
}
