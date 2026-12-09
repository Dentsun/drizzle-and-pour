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
// A reservation stays open for the whole life of its hold, so the threshold must be past the longest hold life: only
// then is a still-open row an orphan (a crash between reserve and hold). A Release before its Authorize leaves a
// released tombstone instead, which is never counted (ADR 0116). Nothing sweeps an orphan, so it stays counted until
// it is released (ADR 0029).
func (p *Policy) RegisterStuckGauge(meter metric.Meter, after time.Duration) error {
	return registerStuckGauge(meter, db.New(p.pool).CountStuckReservations, p.clock, after)
}

func registerStuckGauge(meter metric.Meter, count stuckCounter, clk clock.Clock, after time.Duration) error {
	_, err := meter.Int64ObservableGauge("drizzle_policy_stuck_reservations",
		metric.WithDescription("Reservations still open after the stuck-after time, which is set past the longest hold life."),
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
