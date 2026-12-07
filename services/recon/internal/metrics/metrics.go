// Package metrics exports recon's open exceptions for the Grafana dashboards and alerts. Names carry no unit option, so
// the Collector keeps them as written.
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

const readTimeout = 2 * time.Second

// Open is one exception that is still open.
type Open struct {
	Type     string
	OpenedAt time.Time
}

// Source lists the open exceptions.
type Source interface {
	OpenExceptions(ctx context.Context) ([]Open, error)
}

// Register exports drizzle_recon_exceptions_open{type} and drizzle_recon_exception_max_age_seconds from one read of the
// open exceptions, so the two always agree. A read that fails reports nothing, never a zero: zero would say the book is
// clean. With none open the age is 0 and the count has no point, since it has no type to carry.
func Register(meter metric.Meter, src Source, clk clock.Clock) error {
	open, err := meter.Int64ObservableGauge("drizzle_recon_exceptions_open",
		metric.WithDescription("Recon exceptions not yet resolved, by type. Should be zero."))
	if err != nil {
		return err
	}
	maxAge, err := meter.Int64ObservableGauge("drizzle_recon_exception_max_age_seconds",
		metric.WithDescription("Seconds the oldest open recon exception has been open; 0 when none is."))
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		list, err := src.OpenExceptions(ctx)
		if err != nil {
			slog.Warn("recon exception metrics", "err", err)
			return nil
		}
		byType := map[string]int64{}
		var oldest int64
		for _, e := range list {
			byType[e.Type]++
			oldest = max(oldest, int64(clk.Now().Sub(e.OpenedAt).Seconds()))
		}
		for ty, n := range byType {
			o.ObserveInt64(open, n, metric.WithAttributes(attribute.String("type", ty)))
		}
		o.ObserveInt64(maxAge, oldest)
		return nil
	}, open, maxAge)
	return err
}

// Store reads the exceptions table as the service's own role.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Source over recon's database.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// OpenExceptions implements Source.
func (s *Store) OpenExceptions(ctx context.Context) ([]Open, error) {
	rows, err := s.pool.Query(ctx, `select type, opened_at from exceptions where status = 'open'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Open
	for rows.Next() {
		var e Open
		if err := rows.Scan(&e.Type, &e.OpenedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
