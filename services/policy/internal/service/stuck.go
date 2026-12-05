package service

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

const stuckCountTimeout = 2 * time.Second

type stuckCounter func(ctx context.Context, olderThan time.Time) (int64, error)

// RegisterStuckGauge exposes drizzle_policy_stuck_reservations: the reservations still open after the given time.
// A reservation orphaned by a crash or a Release that overtook its Authorize stays counted against its day until the
// UTC day rolls over, so a growing gauge is the signal (ADR 0029).
func (p *Policy) RegisterStuckGauge(meter metric.Meter, after time.Duration) error {
	return registerStuckGauge(meter, db.New(p.pool).CountStuckReservations, p.clock, after)
}

func registerStuckGauge(meter metric.Meter, count stuckCounter, clk clock.Clock, after time.Duration) error {
	_, err := meter.Int64ObservableGauge("drizzle_policy_stuck_reservations",
		metric.WithDescription("Reservations still open after the stuck-after time."),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			ctx, cancel := context.WithTimeout(ctx, stuckCountTimeout)
			defer cancel()
			n, err := count(ctx, clk.Now().Add(-after))
			if err != nil {
				slog.Error("count stuck reservations", "err", err)
				return nil
			}
			o.Observe(n)
			return nil
		}))
	return err
}
