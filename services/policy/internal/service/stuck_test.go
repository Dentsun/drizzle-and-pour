package service

import (
	"context"
	"errors"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func collect(t *testing.T, count stuckCounter) (value int64, reported bool, cutoff time.Time) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	counter := func(ctx context.Context, olderThan time.Time) (int64, error) {
		cutoff = olderThan
		return count(ctx, olderThan)
	}
	if err := registerStuckGauge(meter, counter, clock.NewFake(now), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "drizzle_policy_stuck_reservations" {
				continue
			}
			g := m.Data.(metricdata.Gauge[int64])
			for _, dp := range g.DataPoints {
				return dp.Value, true, cutoff
			}
		}
	}
	return 0, false, cutoff
}

func TestStuckGauge_ReportsTheCountOlderThanTheCutoff(t *testing.T) {
	value, reported, cutoff := collect(t, func(context.Context, time.Time) (int64, error) { return 3, nil })
	if !reported || value != 3 {
		t.Fatalf("gauge = %d (reported %v), want 3", value, reported)
	}
	if want := now.Add(-5 * time.Minute); !cutoff.Equal(want) {
		t.Fatalf("counted reservations older than %s, want %s", cutoff, want)
	}
}

func TestStuckGauge_ReportsNothingWhenTheCountFails(t *testing.T) {
	if _, reported, _ := collect(t, func(context.Context, time.Time) (int64, error) { return 0, errors.New("db down") }); reported {
		t.Fatal("a failed count must report nothing, not zero")
	}
}
