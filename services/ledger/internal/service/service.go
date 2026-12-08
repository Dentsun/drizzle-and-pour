// Package service implements ledger.v1.LedgerService on PostgreSQL.
package service

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
)

// Ledger serves LedgerService. Connect its pool as ledger_app, never as the table owner (INV-3).
type Ledger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	pool *pgxpool.Pool
	// AfterPlaceHold, when set, runs with the lifecycle ID after a PlaceHold's transaction commits and before it
	// replies: the chaos tests' crash point, so the caller loses the reply to a hold that exists.
	AfterPlaceHold func(lifecycleID string)
}

// New returns a Ledger on pool.
func New(pool *pgxpool.Pool) *Ledger { return &Ledger{pool: pool} }

// inTx runs fn in one READ COMMITTED database transaction and commits it. The events fn collects are written to the
// outbox in that same transaction once fn succeeds. The commit is inside the mapping because the balance trigger fires there.
func (l *Ledger) inTx(ctx context.Context, op string, fn func(q *db.Queries, ev *events) error) error {
	tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return failed(op, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var ev events
	if err := fn(db.New(tx), &ev); err != nil {
		return failed(op, err)
	}
	for _, e := range ev {
		if err := outbox.Insert(ctx, tx, e); err != nil {
			return failed(op, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return failed(op, err)
	}
	return nil
}
