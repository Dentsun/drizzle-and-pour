// Package service implements ledger.v1.LedgerService on PostgreSQL. RPCs not built yet return Unimplemented.
package service

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
)

// Ledger serves LedgerService. Connect its pool as ledger_app, never as the table owner (INV-3).
type Ledger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	pool *pgxpool.Pool
}

// New returns a Ledger on pool.
func New(pool *pgxpool.Pool) *Ledger { return &Ledger{pool: pool} }

// inTx runs fn in one READ COMMITTED database transaction and commits it. The commit is inside the mapping
// because the balance trigger fires there.
func (l *Ledger) inTx(ctx context.Context, op string, fn func(q *db.Queries) error) error {
	tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return failed(op, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(db.New(tx)); err != nil {
		return failed(op, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return failed(op, err)
	}
	return nil
}
