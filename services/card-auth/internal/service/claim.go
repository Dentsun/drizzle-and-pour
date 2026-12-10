package service

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

// oneBaseAuthIndex is the unique index that allows a lifecycle one base authorization.
const oneBaseAuthIndex = "auth_messages_one_base_auth_idx"

const pollEvery = 2 * time.Millisecond

// claim is the outcome of claiming a message. When owner is false, row is the settled state of an earlier attempt.
// restarted is set when this attempt took over a stale claim and so starts a new deadline. refused is set when the
// lifecycle already has a base authorization under another STAN: nothing was claimed and nothing may be called.
type claim struct {
	row       db.AuthMessage
	owner     bool
	restarted bool
	refused   bool
}

// claim inserts the dedupe row in its own transaction, committed before any call goes out. A message that is already
// claimed waits for its first attempt (a live duplicate is never answered 91) or takes over a claim whose owner is gone.
func (h *Handler) claim(ctx context.Context, r *request) (claim, error) {
	q := db.New(h.pool)
	now := h.clock.Now()
	var newTotal *int64
	if r.hasNewTotal {
		newTotal = &r.newTotal
	}
	_, err := q.ClaimMessage(ctx, db.ClaimMessageParams{
		DedupeKey: r.key, Kind: r.kind, LifecycleID: r.lifecycle, Stan: r.stan, AmountMinor: r.amount, NewTotalMinor: newTotal, Now: now,
	})
	if err == nil {
		return claim{owner: true}, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == oneBaseAuthIndex {
		// The same message racing its own claim is a duplicate, not a second authorization.
		if _, err := q.GetMessage(ctx, r.key); errors.Is(err, pgx.ErrNoRows) {
			return claim{refused: true}, nil
		} else if err != nil {
			return claim{}, err
		}
		return h.awaitSettled(ctx, q, r.key)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return claim{}, err
	}
	return h.awaitSettled(ctx, q, r.key)
}

// awaitSettled polls the row until it leaves in_flight. A row older than the deadline plus the mark budget has no live
// owner (past its deadline the owner may still be marking the row void_pending, which takes up to the mark budget): one
// waiter wins the takeover and runs the steps again (every call downstream is keyed, so that is safe), the rest keep
// polling. The wait is capped at three deadlines plus the mark budget, so it always reaches the takeover point, and
// when the cap is hit there is no reply.
func (h *Handler) awaitSettled(ctx context.Context, q *db.Queries, key string) (claim, error) {
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*h.opts.Deadline+h.opts.MarkBudget)
	defer cancel()
	stale := h.opts.Deadline + h.opts.MarkBudget
	for {
		row, err := q.GetMessage(waitCtx, key)
		if err != nil {
			return claim{}, err
		}
		if row.Status != statusInFlight {
			return claim{row: row}, nil
		}
		now := h.clock.Now()
		if now.Sub(row.CreatedAt) >= stale {
			_, err := q.TakeOverMessage(waitCtx, db.TakeOverMessageParams{DedupeKey: key, Now: now, Cutoff: now.Add(-stale)})
			if err == nil {
				return claim{row: row, owner: true, restarted: true}, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return claim{}, err
			}
			continue
		}
		t := time.NewTimer(pollEvery)
		select {
		case <-t.C:
		case <-waitCtx.Done():
			t.Stop()
			return claim{}, waitCtx.Err()
		}
	}
}

// ownerCtx gives a takeover its own deadline: the waiter spent its first one polling.
func (h *Handler) ownerCtx(ctx context.Context, c claim) (context.Context, context.CancelFunc) {
	if !c.restarted {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), h.opts.Deadline)
}

// stored reads a message's row on the pool. Never call it while a transaction of the same handler is open: the pool
// may have no second connection to give.
func (h *Handler) stored(ctx context.Context, key string) (db.AuthMessage, error) {
	return db.New(h.pool).GetMessage(ctx, key)
}
