package transfer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

// Cancelling is an unverified transfer whose operator-sent cancel is in flight on the same nonce. It is not final.
const Cancelling = "cancelling"

// CancelUnverified's refusals. Each message starts with its reason, which callers pass on as the first word.
var (
	ErrNotUnverified    = errors.New("not_unverified: the transfer is still in flight; wait for it to end")
	ErrStillPending     = errors.New("still_pending: a hash of the transfer or its cancel is mined but not final, or its nonce is used at the newest block only; try again later")
	ErrNonceUsed        = errors.New("nonce_used: another transaction used the transfer's nonce; nothing was sent")
	ErrBadReceipt       = errors.New("bad_receipt: the transfer mined a token Transfer log that does not match the intent")
	ErrCancelUnverified = errors.New("cancel_unverified: the transfer's cancel ended without a result; it needs a hand check")
)

// CancelUnverified is the operator's way out of an unverified transfer. It looks at the chain again (recheck) and acts
// on decide: it confirms, fails or cancels the transfer, refuses, or moves it to cancelling and stores its cancel on
// the same nonce, for Resolve to send. A transfer already cancelling or final is returned as it stands, so a repeat
// sends nothing; one still in flight is ErrNotUnverified. Only the call whose transition commits writes the event.
func CancelUnverified(ctx context.Context, pool *pgxpool.Pool, c chain.Adapter, clk clock.Clock, need int, intentKey string) (db.Transfer, error) {
	q := db.New(pool)
	t, err := q.GetTransfer(ctx, intentKey)
	if done, err := asItStands(t, err); done {
		return t, err
	}
	r, err := recheck(ctx, q, c, t, need)
	if err != nil {
		return t, err
	}
	// A concurrent call may have moved the transfer while this one read the chain; it stored the cancel in the same
	// transaction as the move, so reading the row after the cancel shows the move.
	t, err = q.GetTransfer(ctx, intentKey)
	if done, err := asItStands(t, err); done {
		return t, err
	}
	res, m := decide(r)
	switch res {
	case resolveStillPending:
		return t, ErrStillPending
	case resolveNonceUsed:
		return t, ErrNonceUsed
	case resolveBadReceipt:
		return t, ErrBadReceipt
	case resolveCancelUnverified:
		return t, ErrCancelUnverified
	}
	now := clk.Now()
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if res != resolveSendCancel {
			return settle(ctx, tx, t, Unverified, res, m, r.Head, now)
		}
		moved, err := db.New(tx).MoveStatus(ctx, db.MoveStatusParams{ToStatus: Cancelling, Now: now, IntentKey: intentKey, FromStatus: Unverified})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return db.New(tx).InsertCancel(ctx, db.InsertCancelParams{
			IntentKey: cancelPrefix + intentKey, Address: moved.FromAddress, Nonce: moved.Nonce, GasLimit: cancelGas, Now: now,
		})
	})
	if err != nil {
		return t, err
	}
	return q.GetTransfer(ctx, intentKey)
}

// asItStands reports whether CancelUnverified answers with the row as read: a read error, a transfer already
// cancelling or final (a repeat), or one still in flight (ErrNotUnverified). Only an unverified transfer goes on.
func asItStands(t db.Transfer, err error) (bool, error) {
	switch {
	case err != nil:
		return true, err
	case t.Status == Unverified:
		return false, nil
	case t.Status == "intent" || t.Status == "submitted":
		return true, ErrNotUnverified
	}
	return true, nil
}

// FinishResolve ends a cancelling transfer once Resolve's cancel ended (cancelEnd: confirmed, reverted or unverified).
// A confirmed or reverted cancel spent the nonce, so the transfer is cancelled. An unverified cancel leaves the nonce
// open to question: the chain is checked again, and the transfer's own final hash wins (it mined first); otherwise it
// goes back to unverified with no new event, as the cancel's own transfer.failed explains it. A retry after the commit
// finds nothing cancelling and does nothing.
func (a *Activities) FinishResolve(ctx context.Context, intentKey, cancelEnd string) error {
	q := db.New(a.Pool)
	t, err := q.GetTransfer(ctx, intentKey)
	if err != nil || t.Status != Cancelling {
		return err
	}
	res, m, head := resolveCancelled, minedHash{}, uint64(0)
	if cancelEnd == Unverified {
		r, err := recheck(ctx, q, a.Chain, t, a.Confirmations)
		if err != nil {
			return err
		}
		res, m = decide(r)
		head = r.Head
	}
	now := a.Clock.Now()
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		return settle(ctx, tx, t, Cancelling, res, m, head, now)
	})
}

// settle moves the transfer from from to the end that res names, and writes that end's event in tx: confirmed (with
// the mined hash, block and confirmations), failed{reverted} or cancelled{cancelled_by_operator}. Any other res sends
// the transfer back to unverified with no event. No row moved means another call already ended it.
func settle(ctx context.Context, tx pgx.Tx, t db.Transfer, from string, res resolution, m minedHash, head uint64, now time.Time) error {
	p := db.MoveStatusParams{ToStatus: Unverified, Now: now, IntentKey: t.IntentKey, FromStatus: from}
	switch res {
	case resolveConfirm:
		block, n := int64(m.Block), int32(confirmations(m.Block, head)) //nolint:gosec // G115: bounded by the chain's height
		p.ToStatus, p.TxHash, p.BlockNumber, p.Confirmations = Confirmed, &m.Hash, &block, &n
	case resolveFail:
		p.ToStatus = "failed"
	case resolveCancelled:
		p.ToStatus = "cancelled"
	}
	moved, err := db.New(tx).MoveStatus(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch res {
	case resolveConfirm:
		return publish(ctx, tx, t.IntentKey, "transfer.confirmed", now, confirmedEvent(moved, m.Hash, m.Block))
	case resolveFail:
		return publish(ctx, tx, t.IntentKey, "transfer.failed", now, &eventsv1.TransferFailed{
			IntentKey: t.IntentKey, Reason: "reverted", Kind: t.Kind, BusinessDate: businessDate(t.IntentKey, now),
		})
	case resolveCancelled:
		return publish(ctx, tx, t.IntentKey, "transfer.failed", now, &eventsv1.TransferFailed{
			IntentKey: t.IntentKey, Reason: "cancelled_by_operator", CancelIntentKey: cancelPrefix + t.IntentKey, Kind: t.Kind,
			BusinessDate: businessDate(t.IntentKey, now),
		})
	}
	return nil
}

// recheck reads, and only reads, what decide needs: a receipt for every signed attempt of t and of its cancel, the
// head, and t's sender's nonce at the head and at the confirmed height. A failed chain read is ErrChain.
func recheck(ctx context.Context, q *db.Queries, c chain.Adapter, t db.Transfer, need int) (rechecked, error) {
	r := rechecked{Need: need, Nonce: uint64(t.Nonce)} //nolint:gosec // G115: checked non-negative by the schema
	var err error
	if r.Head, err = c.Head(ctx); err != nil {
		return r, fmt.Errorf("%w: head: %w", ErrChain, err)
	}
	from := common.HexToAddress(t.FromAddress)
	if r.HeadNonce, err = c.NonceAt(ctx, from, r.Head); err != nil {
		return r, fmt.Errorf("%w: nonce: %w", ErrChain, err)
	}
	if r.ConfirmedNonce, err = c.NonceAt(ctx, from, ConfirmedHeight(r.Head, need)); err != nil {
		return r, fmt.Errorf("%w: nonce: %w", ErrChain, err)
	}
	if r.Original, err = minedAttempts(ctx, q, c, t, true); err != nil {
		return r, err
	}
	cancel, err := q.GetTransfer(ctx, cancelPrefix+t.IntentKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.CancelExists = true
	r.Cancel, err = minedAttempts(ctx, q, c, cancel, false)
	return r, err
}

// minedAttempts is every signed attempt of t that has a receipt; withLog also checks the token Transfer log of a
// successful settlement or sweep.
func minedAttempts(ctx context.Context, q *db.Queries, c chain.Adapter, t db.Transfer, withLog bool) ([]minedHash, error) {
	attempts, err := q.ListAttempts(ctx, t.IntentKey)
	if err != nil {
		return nil, err
	}
	var out []minedHash
	for _, at := range attempts {
		receipt, err := c.Receipt(ctx, common.HexToHash(*at.TxHash))
		if err != nil {
			return nil, fmt.Errorf("%w: receipt: %w", ErrChain, err)
		}
		if receipt == nil {
			continue
		}
		m := minedHash{Hash: *at.TxHash, Block: receipt.BlockNumber.Uint64(), Succeeded: receipt.Status == types.ReceiptStatusSuccessful}
		m.LogOK = withLog && m.Succeeded && (t.Kind != "settlement" && t.Kind != "sweep" || checkTransferLog(t, receipt) == nil)
		out = append(out, m)
	}
	return out, nil
}
