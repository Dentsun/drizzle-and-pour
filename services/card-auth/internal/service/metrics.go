package service

import (
	"context"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Millisecond-scale buckets: the default ones start at 5 seconds, far above the 80 ms deadline.
var latencyBuckets = metric.WithExplicitBucketBoundaries(0.001, 0.0025, 0.005, 0.01, 0.02, 0.04, 0.08, 0.12, 0.25, 1)

// metrics are card-auth's OTel instruments. otel.Setup pushes them, so there is no scrape port.
type metrics struct {
	requests    metric.Int64Counter
	duration    metric.Float64Histogram
	stages      metric.Float64Histogram
	voidPending atomic.Int64
}

func newMetrics(meter metric.Meter) (*metrics, error) {
	m := &metrics{}
	var err error
	if m.requests, err = meter.Int64Counter("drizzle_auth_requests_total",
		metric.WithDescription("Messages handled, by MTI and the response code sent (none when no reply was sent).")); err != nil {
		return nil, err
	}
	if m.duration, err = meter.Float64Histogram("drizzle_auth_duration_seconds", metric.WithUnit("s"), latencyBuckets,
		metric.WithDescription("Time from receipt to reply, by outcome.")); err != nil {
		return nil, err
	}
	if m.stages, err = meter.Float64Histogram("drizzle_auth_stage_duration_seconds", metric.WithUnit("s"), latencyBuckets,
		metric.WithDescription("Time in each stage: parse, queue (waiting for the card's earlier taps), policy, ledger, persist.")); err != nil {
		return nil, err
	}
	_, err = meter.Int64ObservableGauge("drizzle_auth_void_pending",
		metric.WithDescription("Messages answered 91 whose hold and reservation are not yet released."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(m.voidPending.Load())
			return nil
		}))
	return m, err
}

func (m *metrics) request(ctx context.Context, mti, code string) {
	m.requests.Add(ctx, 1, metric.WithAttributes(attribute.String("mti", mti), attribute.String("response_code", code)))
}

func (m *metrics) total(ctx context.Context, outcome string, d time.Duration) {
	m.duration.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m *metrics) stage(ctx context.Context, stage string, d time.Duration) {
	m.stages.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("stage", stage)))
}
