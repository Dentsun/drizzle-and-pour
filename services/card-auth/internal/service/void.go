package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"
	moov "github.com/moov-io/iso8583"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

const (
	// markBudget bounds the void_pending mark, on a context of its own: the handler's is already spent.
	markBudget = 20 * time.Millisecond
	// voidCallTimeout bounds each call the void loop makes.
	voidCallTimeout = 2 * time.Second
)

// markVoid is the one path for a failure that is not a typed refusal. It records void_pending, and only then answers
// from the row: 91 when the mark took, the stored reply when the completion won the race. If the mark itself fails
// there is no reply, and the network's retry or the stale takeover picks the message up again.
func (h *Handler) markVoid(ctx context.Context, msg *moov.Message, r *request) (*moov.Message, string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markBudget)
	defer cancel()
	q := db.New(h.pool)
	if _, err := q.MarkVoidPending(ctx, db.MarkVoidPendingParams{DedupeKey: r.key, Now: h.clock.Now()}); err != nil {
		slog.ErrorContext(ctx, "card-auth: could not mark the message void_pending, sending no reply", "stan", r.stan, "err", err)
		return nil, outcomeNoReply
	}
	row, err := q.GetMessage(ctx, r.key)
	if err != nil {
		slog.ErrorContext(ctx, "card-auth: could not re-read the message after marking it", "stan", r.stan, "err", err)
		return nil, outcomeNoReply
	}
	return replyFromRow(msg, row), outcomeOf(row)
}

// RunVoidLoop releases the holds and reservations of void_pending rows every VoidInterval until ctx ends. Every
// replica runs it; skip locked keeps two from working one row.
func (h *Handler) RunVoidLoop(ctx context.Context) {
	tick := time.NewTicker(h.opts.VoidInterval)
	defer tick.Stop()
	for {
		h.VoidPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// VoidPending voids every void_pending row it can reach and returns how many it finished. A row that fails stays
// pending and goes to the back of the queue, so one stuck row does not starve the others, and the pass ends.
func (h *Handler) VoidPending(ctx context.Context) int {
	done := 0
	for ctx.Err() == nil && h.voidOne(ctx) {
		done++
	}
	if n, err := db.New(h.pool).CountVoidPending(ctx); err == nil {
		h.metrics.voidPending.Store(n)
	}
	return done
}

// voidOne takes one void_pending row, releases the hold and then the reservation, and marks the row voided, all on
// one transaction so the row stays locked meanwhile. It reports whether the row was voided. A panic is recovered, so a
// row that crashes it cannot crash-loop every replica: it rolls back and goes to the back of the queue.
func (h *Handler) voidOne(ctx context.Context) (voided bool) {
	var key string
	defer func() {
		if rec := recover(); rec != nil {
			// The panic value could be anything, so only its type is logged; the stack shows where.
			slog.ErrorContext(ctx, "card-auth: void panic", "panic_type", fmt.Sprintf("%T", rec), "stack", string(debug.Stack()))
			voided = false
			if key != "" {
				_ = db.New(h.pool).BumpVoidPending(context.WithoutCancel(ctx), db.BumpVoidPendingParams{DedupeKey: key, Now: h.clock.Now()})
			}
		}
	}()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return false
	}
	defer rollback(ctx, tx)
	q := db.New(tx)
	row, err := q.NextVoidPending(ctx)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			slog.ErrorContext(ctx, "card-auth: void loop cannot read the queue", "err", err)
		}
		return false
	}
	key = row.DedupeKey
	if err := h.release(ctx, row); err != nil {
		slog.WarnContext(ctx, "card-auth: void failed, will retry", "stan", row.Stan, "err", err)
		if err := q.BumpVoidPending(ctx, db.BumpVoidPendingParams{DedupeKey: row.DedupeKey, Now: h.clock.Now()}); err == nil {
			_ = tx.Commit(ctx)
		}
		return false
	}
	if _, err := q.MarkVoided(ctx, db.MarkVoidedParams{DedupeKey: row.DedupeKey, Now: h.clock.Now()}); err != nil {
		return false
	}
	return tx.Commit(ctx) == nil
}

// release gives back what a timed-out message may have taken: the ledger hold (a base authorization releases all
// that remains, an increment only itself) and then policy's reservation. A hold that is already ended counts as released.
func (h *Handler) release(ctx context.Context, row db.AuthMessage) error {
	req := &ledgerv1.ReleaseHoldRequest{IdempotencyKey: "void:" + row.LifecycleID + ":" + row.Stan, LifecycleId: row.LifecycleID}
	if row.Kind == kindIncrement {
		req.AmountMinor, req.IncrementKey = row.AmountMinor, incrementKey(row.LifecycleID, row.Stan)
	}
	lctx, cancel := context.WithTimeout(ctx, voidCallTimeout)
	defer cancel()
	if _, err := h.ledger.ReleaseHold(lctx, req); err != nil && !alreadyEnded(err) {
		return err
	}
	return h.releaseReservationFor(ctx, row.LifecycleID, row.Stan, voidCallTimeout)
}

// alreadyEnded reports a typed refusal that means there is nothing left to release.
func alreadyEnded(err error) bool {
	switch ledgerReason(err) {
	case commonv1.Reason_REASON_HOLD_NOT_ACTIVE, commonv1.Reason_REASON_LIFECYCLE_REVERSED:
		return true
	}
	return false
}
