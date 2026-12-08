// Package metrics exports the settlement figures the Grafana dashboards and alerts read, from pour's own batches. Names
// carry no unit option, so the Collector keeps them as written.
package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	readTimeout = 2 * time.Second
	// recentDays caps the business_date label so the series count stays fixed.
	recentDays = 14
)

// Net is one business date's settlement net in cents.
type Net struct {
	Date  string
	Minor int64
}

// Source is what the gauges read.
type Source interface {
	// RecentNets is the newest batches' nets, newest first, at most limit.
	RecentNets(ctx context.Context, limit int) ([]Net, error)
	// OldestUnsettled is when the oldest batch that is not settled was created; false when every batch is settled.
	OldestUnsettled(ctx context.Context) (time.Time, bool, error)
}

// Register exports drizzle_settlement_net_minor{business_date} and drizzle_settlement_pending_seconds. A read that
// fails reports nothing, never a zero: zero would say every day is settled.
func Register(meter metric.Meter, src Source, clk clock.Clock) error {
	if _, err := meter.Int64ObservableGauge("drizzle_settlement_net_minor",
		metric.WithDescription("Net the network is paid for each of the last business dates, in cents."),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			ctx, cancel := context.WithTimeout(ctx, readTimeout)
			defer cancel()
			nets, err := src.RecentNets(ctx, recentDays)
			if err != nil {
				slog.Warn("settlement net metric", "err", err)
				return nil
			}
			for _, n := range nets {
				o.Observe(n.Minor, metric.WithAttributes(attribute.String("business_date", n.Date)))
			}
			return nil
		})); err != nil {
		return err
	}
	_, err := meter.Int64ObservableGauge("drizzle_settlement_pending_seconds",
		metric.WithDescription("Seconds since the oldest business day that is not settled was closed; 0 when every day is settled."),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			ctx, cancel := context.WithTimeout(ctx, readTimeout)
			defer cancel()
			since, open, err := src.OldestUnsettled(ctx)
			if err != nil {
				slog.Warn("settlement pending metric", "err", err)
				return nil
			}
			if !open {
				o.Observe(0)
				return nil
			}
			o.Observe(max(0, int64(clk.Now().Sub(since).Seconds())))
			return nil
		}))
	return err
}

// Store reads the batches table as the service's own role.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Source over pour's database.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// RecentNets implements Source.
func (s *Store) RecentNets(ctx context.Context, limit int) ([]Net, error) {
	rows, err := s.pool.Query(ctx, `select to_char(business_date, 'YYYY-MM-DD'), net_minor from settlement_batches where status in ('computed', 'settling', 'settled', 'receivable') order by business_date desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Net
	for rows.Next() {
		var n Net
		if err := rows.Scan(&n.Date, &n.Minor); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// OldestUnsettled implements Source. A receivable day (the network owes us, nothing to pay) is final, so it counts as
// settled; every other status, including one added later, counts as open until it is settled.
func (s *Store) OldestUnsettled(ctx context.Context) (time.Time, bool, error) {
	var since *time.Time
	if err := s.pool.QueryRow(ctx, `select min(created_at) from settlement_batches where status not in ('settled', 'receivable')`).Scan(&since); err != nil {
		return time.Time{}, false, err
	}
	if since == nil {
		return time.Time{}, false, nil
	}
	return *since, true, nil
}
