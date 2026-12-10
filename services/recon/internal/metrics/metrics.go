// Package metrics exports recon's open exceptions and the database's replication slots for the Grafana dashboards and
// alerts. Names carry no unit option, so the Collector keeps them as written.
package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const readTimeout = 2 * time.Second

// Open is the open exceptions of one type: how many, and when the oldest was opened.
type Open struct {
	Type   string
	Count  int64
	Oldest time.Time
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
		var oldest int64
		for _, e := range list {
			o.ObserveInt64(open, e.Count, metric.WithAttributes(attribute.String("type", e.Type)))
			oldest = max(oldest, int64(clk.Now().Sub(e.Oldest).Seconds()))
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
	rows, err := s.pool.Query(ctx, `select type, count(*), min(opened_at) from exceptions where status = 'open' group by type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Open
	for rows.Next() {
		var e Open
		if err := rows.Scan(&e.Type, &e.Count, &e.Oldest); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Slot is one replication slot: the WAL it holds back from removal, and whether a reader (a Debezium connector) is
// attached.
type Slot struct {
	Name     string
	LagBytes int64
	Active   bool
}

// SlotSource lists the replication slots.
type SlotSource interface {
	ReplicationSlots(ctx context.Context) ([]Slot, error)
}

// RegisterSlots exports drizzle_replication_slot_lag_bytes{slot} and drizzle_replication_slot_active{slot}. A stuck
// connector shows as its slot going inactive and its lag growing; the outbox table cannot show it, since rows are never
// marked published. A failed read reports nothing. With no slot the lag is 0 and active has no point.
func RegisterSlots(meter metric.Meter, src SlotSource) error {
	lag, err := meter.Int64ObservableGauge("drizzle_replication_slot_lag_bytes",
		metric.WithDescription("Bytes of WAL each replication slot keeps from removal; 0 when there is no slot."))
	if err != nil {
		return err
	}
	active, err := meter.Int64ObservableGauge("drizzle_replication_slot_active",
		metric.WithDescription("1 while a reader is attached to the replication slot, 0 when none is."))
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		slots, err := src.ReplicationSlots(ctx)
		if err != nil {
			slog.Warn("replication slot metrics", "err", err)
			return nil
		}
		if len(slots) == 0 {
			o.ObserveInt64(lag, 0)
		}
		for _, s := range slots {
			slot := metric.WithAttributes(attribute.String("slot", s.Name))
			var attached int64
			if s.Active {
				attached = 1
			}
			o.ObserveInt64(lag, s.LagBytes, slot)
			o.ObserveInt64(active, attached, slot)
		}
		return nil
	}, lag, active)
	return err
}

// SlotStore reads pg_replication_slots through a login that has pg_monitor and no table grant.
type SlotStore struct{ pool *pgxpool.Pool }

// NewSlotStore returns a SlotSource over pool.
func NewSlotStore(pool *pgxpool.Pool) *SlotStore { return &SlotStore{pool: pool} }

// ReplicationSlots implements SlotSource. A slot with no restart LSN (never used, or its WAL already lost) holds none.
func (s *SlotStore) ReplicationSlots(ctx context.Context) ([]Slot, error) {
	rows, err := s.pool.Query(ctx, `select slot_name, coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn), 0)::bigint, active
		from pg_replication_slots order by slot_name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Slot])
}
