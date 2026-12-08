// Package prune runs a service's daily delete of its old outbox and inbox rows, in the service's own process
// (ADR 0114).
package prune

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
)

const (
	// OutboxAfter is the default outbox retention: Kafka keeps a topic 168 hours, so a row outlives any publication.
	OutboxAfter = 168 * time.Hour
	// InboxAfter is the default inbox retention, longer than Kafka's redelivery window, so a redelivered event still
	// finds its row and applies once (INV-5).
	InboxAfter = 336 * time.Hour
	// Batch is the most rows one delete statement removes.
	Batch = 1000
	every = 24 * time.Hour
)

// Table is one table's prune.
type Table struct {
	name  string
	after time.Duration
	prune func(ctx context.Context, pool *pgxpool.Pool, before time.Time, batch int) (int64, error)
}

// Outbox prunes the outbox rows created more than after ago.
func Outbox(after time.Duration) Table {
	return Table{name: "outbox", after: after, prune: outbox.Prune}
}

// Inbox prunes the inbox rows handled more than after ago.
func Inbox(after time.Duration) Table { return Table{name: "inbox", after: after, prune: inbox.Prune} }

// After reads the environment variable name as a positive Go duration, or returns def when it is unset or empty.
func After(name string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as %s, got %q", name, def, v)
	}
	return d, nil
}

// Daily prunes each table once at start and then every 24 hours until ctx ends. A failed prune is logged and tried
// again the next day; it never stops the service.
func Daily(ctx context.Context, pool *pgxpool.Pool, clk clock.Clock, tables ...Table) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		once(ctx, pool, clk, tables...)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func once(ctx context.Context, pool *pgxpool.Pool, clk clock.Clock, tables ...Table) {
	for _, t := range tables {
		before := clk.Now().Add(-t.after)
		n, err := t.prune(ctx, pool, before, Batch)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("prune failed", "table", t.name, "deleted", n, "err", err)
			}
			continue
		}
		slog.Info("pruned", "table", t.name, "before", before, "deleted", n)
	}
}
