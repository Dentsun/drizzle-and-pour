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
	open []Open
	err  error
}

func (f fakeSource) OpenExceptions(context.Context) ([]Open, error) { return f.open, f.err }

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

func points(ms map[string]metricdata.Metrics, name string) []metricdata.DataPoint[int64] {
	m, ok := ms[name]
	if !ok {
		return nil
	}
	return m.Data.(metricdata.Gauge[int64]).DataPoints
}

func TestMetrics_ReconExceptionsOpen_CountByType(t *testing.T) {
	src := fakeSource{open: []Open{
		{Type: "bank_mismatch", OpenedAt: now.Add(-time.Minute)},
		{Type: "recon_break", OpenedAt: now.Add(-time.Hour)},
		{Type: "recon_break", OpenedAt: now.Add(-2 * time.Hour)},
	}}
	got := map[string]int64{}
	for _, dp := range points(collect(t, src), "drizzle_recon_exceptions_open") {
		ty, _ := dp.Attributes.Value("type")
		got[ty.AsString()] = dp.Value
	}
	if len(got) != 2 || got["bank_mismatch"] != 1 || got["recon_break"] != 2 {
		t.Fatalf("open by type = %v, want bank_mismatch 1 and recon_break 2", got)
	}
}

func TestMetrics_ReconExceptionMaxAge_OldestOpenInSeconds(t *testing.T) {
	src := fakeSource{open: []Open{{Type: "a", OpenedAt: now.Add(-90 * time.Minute)}, {Type: "b", OpenedAt: now.Add(-time.Minute)}}}
	ps := points(collect(t, src), "drizzle_recon_exception_max_age_seconds")
	if len(ps) != 1 || ps[0].Value != 5400 {
		t.Fatalf("max age = %+v, want 5400 for the oldest, 90 minutes", ps)
	}
}

func TestMetrics_ReconExceptions_NoneOpenReportsZero(t *testing.T) {
	ms := collect(t, fakeSource{})
	if ps := points(ms, "drizzle_recon_exception_max_age_seconds"); len(ps) != 1 || ps[0].Value != 0 {
		t.Fatalf("max age with none open = %+v, want a point at 0", ps)
	}
	if ps := points(ms, "drizzle_recon_exceptions_open"); len(ps) != 0 {
		t.Fatalf("open count with none open = %+v, want no point (no type to label)", ps)
	}
}

func TestMetrics_ReconExceptions_ReadFailureReportsNothing(t *testing.T) {
	ms := collect(t, fakeSource{err: errors.New("db down")})
	if len(points(ms, "drizzle_recon_exceptions_open")) != 0 || len(points(ms, "drizzle_recon_exception_max_age_seconds")) != 0 {
		t.Fatal("a failed read reported a figure, want nothing: zero would say the book is clean")
	}
}
