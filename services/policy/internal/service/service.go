// Package service implements policy.v1.PolicyService on PostgreSQL.
package service

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// Policy serves PolicyService. Connect its pool as policy_app, never as the table owner.
type Policy struct {
	policyv1.UnimplementedPolicyServiceServer
	pool  *pgxpool.Pool
	clock clock.Clock
}

// New returns a Policy on pool that reads the time from clk.
func New(pool *pgxpool.Pool, clk clock.Clock) *Policy { return &Policy{pool: pool, clock: clk} }

// inTx runs fn in one READ COMMITTED transaction and commits it. Everything fn does must go through the q it is given:
// a query on the pool would take a second connection and can deadlock a small pool under load.
func (p *Policy) inTx(ctx context.Context, op string, fn func(q *db.Queries) error) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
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
