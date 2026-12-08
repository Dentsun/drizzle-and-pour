package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric"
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
	return gather(t, func(m metric.Meter) error { return Register(m, src, clock.NewFake(now)) })
}

func gather(t *testing.T, register func(metric.Meter) error) map[string]metricdata.Metrics {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	if err := register(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")); err != nil {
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
		{Type: "bank_mismatch", Count: 1, Oldest: now.Add(-time.Minute)},
		{Type: "recon_break", Count: 2, Oldest: now.Add(-2 * time.Hour)},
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
	src := fakeSource{open: []Open{{Type: "a", Count: 1, Oldest: now.Add(-90 * time.Minute)}, {Type: "b", Count: 1, Oldest: now.Add(-time.Minute)}}}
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

type fakeSlots struct {
	slots []Slot
	err   error
}

func (f fakeSlots) ReplicationSlots(context.Context) ([]Slot, error) { return f.slots, f.err }

func collectSlots(t *testing.T, src SlotSource) map[string]metricdata.Metrics {
	t.Helper()
	return gather(t, func(m metric.Meter) error { return RegisterSlots(m, src) })
}

func bySlot(t *testing.T, ps []metricdata.DataPoint[int64]) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, dp := range ps {
		slot, _ := dp.Attributes.Value("slot")
		out[slot.AsString()] = dp.Value
	}
	return out
}

func TestSlotLag_OneSeriesPerSlot(t *testing.T) {
	ms := collectSlots(t, fakeSlots{slots: []Slot{{Name: "debezium_ledger", LagBytes: 4096, Active: true}, {Name: "debezium_pour", LagBytes: 0}}})
	if got := bySlot(t, points(ms, "drizzle_replication_slot_lag_bytes")); len(got) != 2 || got["debezium_ledger"] != 4096 || got["debezium_pour"] != 0 {
		t.Fatalf("lag by slot = %v, want debezium_ledger 4096 and debezium_pour 0", got)
	}
	if got := bySlot(t, points(ms, "drizzle_replication_slot_active")); len(got) != 2 || got["debezium_ledger"] != 1 || got["debezium_pour"] != 0 {
		t.Fatalf("active by slot = %v, want debezium_ledger 1 and debezium_pour 0", got)
	}
}

func TestSlotLag_NoSlotsReportsZero(t *testing.T) {
	ms := collectSlots(t, fakeSlots{})
	ps := points(ms, "drizzle_replication_slot_lag_bytes")
	if len(ps) != 1 || ps[0].Value != 0 || ps[0].Attributes.Len() != 0 {
		t.Fatalf("lag with no slots = %+v, want one unlabelled point at 0", ps)
	}
	if ps := points(ms, "drizzle_replication_slot_active"); len(ps) != 0 {
		t.Fatalf("active with no slots = %+v, want no point (no slot to label)", ps)
	}
}

func TestSlotLag_ReadFailureReportsNothing(t *testing.T) {
	ms := collectSlots(t, fakeSlots{err: errors.New("role missing")})
	if len(points(ms, "drizzle_replication_slot_lag_bytes")) != 0 || len(points(ms, "drizzle_replication_slot_active")) != 0 {
		t.Fatal("a failed read reported a figure, want nothing: zero would say no WAL is held back")
	}
}
