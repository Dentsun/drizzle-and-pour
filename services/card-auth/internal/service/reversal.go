package service

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	moov "github.com/moov-io/iso8583"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

// reverse handles a 0400. It never answers 91: when the release cannot be done in time there is no reply, the row stays
// in flight, and the network's retry takes the stale claim over and runs it again.
func (h *Handler) reverse(ctx context.Context, msg *moov.Message) (*moov.Message, string) {
	r, err := parseReversal(msg)
	if err != nil {
		slog.WarnContext(ctx, "card-auth: format error", "mti", "0400", "err", err)
		return formatError(msg)
	}
	annotate(ctx, r)

	c, err := h.claim(ctx, r)
	if err != nil {
		slog.ErrorContext(ctx, "card-auth: claim failed", "stan", r.stan, "err", err)
		return nil, outcomeNoReply
	}
	if !c.owner {
		return replyFromRow(msg, c.row), outcomeReplayed
	}
	ctx, cancel := h.ownerCtx(ctx, c)
	defer cancel()

	row, err := h.applyReversal(ctx, r)
	if err != nil {
		slog.WarnContext(ctx, "card-auth: reversal not completed, sending no reply", "stan", r.stan, "err", err)
		return nil, outcomeNoReply
	}
	return replyFromRow(msg, row), outcomeOf(row)
}

// applyReversal releases the difference between the lifecycle's running total and DE95's new total in one
// transaction. The advisory lock makes two reversals of one lifecycle take turns, so each reads the total the other left.
func (h *Handler) applyReversal(ctx context.Context, r *request) (db.AuthMessage, error) {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return db.AuthMessage{}, err
	}
	defer rollback(ctx, tx)
	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtextextended($1, 0))", "rev:"+r.lifecycle); err != nil {
		return db.AuthMessage{}, err
	}
	q := db.New(tx)
	total, err := q.LifecycleHeld(ctx, r.lifecycle)
	if err != nil {
		return db.AuthMessage{}, err
	}
	plan := planRelease(total, r.newTotal, r.hasNewTotal)
	if plan.call {
		if err := h.releaseForReversal(ctx, r, plan.ledgerAmount); err != nil {
			return db.AuthMessage{}, err
		}
	}

	// Only a lifecycle with an approved authorization has an account to key the event by.
	account, err := q.ApprovedAccount(ctx, r.lifecycle)
	hasAccount := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return db.AuthMessage{}, err
	}
	now := h.clock.Now()
	row, err := q.CompleteReversal(ctx, db.CompleteReversalParams{
		DedupeKey: r.key, AmountMinor: plan.released, AccountID: account.AccountID, LedgerAccountID: account.LedgerAccountID, Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		rollback(ctx, tx)
		return h.stored(ctx, r.key)
	}
	if err != nil {
		return db.AuthMessage{}, err
	}
	if hasAccount {
		ev, err := reversalEvent(ctx, now, r, deref(account.AccountID), deref(account.LedgerAccountID), plan.released)
		if err != nil {
			return db.AuthMessage{}, err
		}
		if err := outbox.Insert(ctx, tx, ev); err != nil {
			return db.AuthMessage{}, err
		}
	}
	return row, tx.Commit(ctx)
}

func (h *Handler) releaseForReversal(ctx context.Context, r *request, amount int64) error {
	start := h.clock.Now()
	defer h.observe(ctx, "ledger", start)
	lctx, cancel := context.WithTimeout(ctx, h.opts.LedgerBudget)
	defer cancel()
	_, err := h.ledger.ReleaseHold(lctx, &ledgerv1.ReleaseHoldRequest{
		IdempotencyKey: "rev:" + r.lifecycle + ":" + r.stan, LifecycleId: r.lifecycle, AmountMinor: amount,
	})
	if err != nil && !alreadyEnded(err) {
		return err
	}
	return nil
}
