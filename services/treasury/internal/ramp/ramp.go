// Package ramp is the Ramp Temporal workflow behind EnsureLiquidity: when the day close finds treasury short, it buys
// exactly the stored shortfall once, with dollars from the bank, through a provider. One order per liquidity key
// ("ramp:liq:<date>") is stored before anything moves; the workflow debits the bank, posts ramp_out, has the provider
// send the USDC to treasury, and once that transfer has its confirmations posts ramp_in and publishes ramp.completed.
// Every step reads the order's status first and every effect is keyed by the order key, so a crash or a retry anywhere
// makes one bank debit, one ramp_out, one provider transfer and one ramp_in.
package ramp

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

// ErrTypeFailed is the non-retryable error of an order's third counted failure; the run ends Failed with it.
const ErrTypeFailed = "ramp_failed"

// ErrFailed is a counted provider failure: a bank refusal (any 4xx), a provider transfer that can never complete, or a
// failure injected into the mock provider.
var ErrFailed = errors.New("ramp: provider failure")

// ErrPending is a provider transfer that is not final yet; it is retried and not counted.
var ErrPending = errors.New("ramp: provider transfer not final yet")

// Order statuses, in the order the workflow moves through them; failed can follow any but confirmed.
const (
	Pending   = "pending"
	Debited   = "debited"
	Sending   = "sending"
	Sent      = "sent"
	Confirmed = "confirmed"
	Failed    = "failed"
)

// Statuses EnsureLiquidity reports.
const (
	StatusNone      = "none"
	StatusPending   = "pending"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
)

// Key is the Ramp order key of a liquidity key: "ramp:" + "liq:<date>".
func Key(liqKey string) string { return "ramp:" + liqKey }

// Provider sends an order's USDC to treasury. Both calls are idempotent by the order key.
type Provider interface {
	// Send starts the order's transfer of base units to treasury, or finds the one already started, and returns its
	// nonce.
	Send(ctx context.Context, key string, base int64) (nonce uint64, err error)
	// Await returns the mined hash once the transfer has its confirmations; ErrPending while not; ErrFailed when it can
	// never complete.
	Await(ctx context.Context, key string) (txHash string, err error)
}

// Plan stores the order once, in one transaction, and returns the stored row. A repeat, even a concurrent one or one
// with another amount, returns the first row: the amount is fixed at insert, so the bank always sees one body per key.
func Plan(ctx context.Context, pool *pgxpool.Pool, key string, businessDate time.Time, amountMinor int64, now time.Time) (db.RampOrder, error) {
	var o db.RampOrder
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.InsertRampOrder(ctx, db.InsertRampOrderParams{IntentKey: key, BusinessDate: businessDate, AmountMinor: amountMinor, Now: now}); err != nil {
			return err
		}
		var err error
		o, err = q.GetRampOrder(ctx, key)
		return err
	})
	return o, err
}

// Rearm re-arms a failed order for an operator's resume number rearm, once: only when rearm is above the order's
// stored count. Under the row lock it sets the order pending with no attempts and stores rearm; the key, the amount
// and the provider transfer (its nonce) stay. It returns the order and whether this call re-armed it.
func Rearm(ctx context.Context, pool *pgxpool.Pool, key string, rearm int32, now time.Time) (db.RampOrder, bool, error) {
	var o db.RampOrder
	var rearmed bool
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		var err error
		if o, err = q.LockRampOrder(ctx, key); err != nil {
			return err
		}
		if o.Status != Failed || o.Rearms >= rearm {
			return nil
		}
		o, err = q.RearmRampOrder(ctx, db.RearmRampOrderParams{Rearm: rearm, Now: now, IntentKey: key})
		rearmed = err == nil
		return err
	})
	return o, rearmed, err
}

// Status is the order's ramp_status for EnsureLiquidity: none without an order, pending while it is in progress,
// completed once confirmed, failed after three counted failures.
func Status(o *db.RampOrder) string {
	switch {
	case o == nil:
		return StatusNone
	case o.Status == Confirmed:
		return StatusCompleted
	case o.Status == Failed:
		return StatusFailed
	default:
		return StatusPending
	}
}

// InProgress reports whether the order's workflow still has work to do.
func InProgress(o db.RampOrder) bool { return o.Status != Confirmed && o.Status != Failed }
