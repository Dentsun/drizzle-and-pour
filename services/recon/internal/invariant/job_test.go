package invariant_test

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/invariant"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/recontest"
)

// gauge collects drizzle_invariant_ok and returns its INV-8 point, reported false when there is none.
func gauge(t *testing.T, reader *sdkmetric.ManualReader) (value int64, reported bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "drizzle_invariant_ok" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Gauge[int64]).DataPoints {
				if v, ok := dp.Attributes.Value(attribute.Key("invariant")); ok && v.AsString() == "INV-8" {
					return dp.Value, true
				}
			}
		}
	}
	return 0, false
}

func TestInvariantJob_INV8_ExportsGauge(t *testing.T) {
	ledger, treasury := recontest.NewFakeLedger(), recontest.NewFakeTreasury()
	ledger.SetBalance("customer:a", 5000)
	ledger.SetBalance("treasury_usdc", 4999)
	treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, DustBase: 10_000})
	reader := sdkmetric.NewManualReader()
	job := invariant.New(ledger, treasury)
	if err := job.Register(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")); err != nil {
		t.Fatal(err)
	}
	if _, reported := gauge(t, reader); reported {
		t.Fatal("the gauge is reported before any check ran, want it absent")
	}

	if err := job.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, reported := gauge(t, reader); !reported || v != 1 {
		t.Fatalf("exact backing: gauge %d (reported %v), want 1", v, reported)
	}

	treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 91, DustBase: 9_999})
	if err := job.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, reported := gauge(t, reader); !reported || v != 0 {
		t.Fatalf("one base unit short: gauge %d (reported %v), want 0", v, reported)
	}
}
