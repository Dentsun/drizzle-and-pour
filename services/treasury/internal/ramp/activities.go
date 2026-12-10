package ramp

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/types/known/structpb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// Activities are the Ramp workflow's steps. They register on the same worker as transfer's and sweep's, by method
// name, so every exported method is prefixed Ramp. Each reads the order first, acts only from its own status, and does
// nothing for a later one.
type Activities struct {
	Pool     *pgxpool.Pool
	Ledger   ledgerv1.LedgerServiceClient
	Bank     Bank
	Provider Provider
	Clock    clock.Clock
}

var rank = map[string]int{Pending: 0, Debited: 1, Sending: 2, Sent: 3, Confirmed: 4}

// RampDebit debits the bank for the order's amount under the order key, then marks it debited.
func (a *Activities) RampDebit(ctx context.Context, key string) error {
	o, act, err := a.at(ctx, key, Pending)
	if err != nil || !act {
		return err
	}
	if err := a.Bank.Debit(ctx, key, o.AmountMinor); err != nil {
		return a.failure(ctx, key, err)
	}
	return a.advance(ctx, key, Pending, Debited)
}

// RampPostOut posts ramp_out (the dollars left the bank and are in transit) under "<key>:out", then marks the order
// sending.
func (a *Activities) RampPostOut(ctx context.Context, key string) error {
	o, act, err := a.at(ctx, key, Debited)
	if err != nil || !act {
		return err
	}
	if err := a.post(ctx, o, key+":out", "ramp_out", "ramp_in_transit", "bank_cash", nil); err != nil {
		return err
	}
	return a.advance(ctx, key, Debited, Sending)
}

// RampSend has the provider send the order's USDC to treasury and stores the transfer's nonce as the order moves to
// sent.
func (a *Activities) RampSend(ctx context.Context, key string) error {
	o, act, err := a.at(ctx, key, Sending)
	if err != nil || !act {
		return err
	}
	nonce, err := a.Provider.Send(ctx, key, usdc.BaseFromCents(o.AmountMinor))
	if err != nil {
		return a.failure(ctx, key, err)
	}
	n := int64(nonce) //nolint:gosec // G115: a nonce never reaches 2^63
	_, err = db.New(a.Pool).SetRampNonce(ctx, db.SetRampNonceParams{ProviderNonce: &n, Now: a.Clock.Now(), IntentKey: key})
	return err
}

// RampAwait returns the provider transfer's mined hash once it has its confirmations. Not final yet is a retryable
// transfer.ErrTypePending, so waiting is retries of one activity.
func (a *Activities) RampAwait(ctx context.Context, key string) (string, error) {
	o, act, err := a.at(ctx, key, Sent)
	if err != nil {
		return "", err
	}
	if !act {
		return deref(o.ProviderTxHash), nil
	}
	hash, err := a.Provider.Await(ctx, key)
	if errors.Is(err, ErrPending) {
		return "", temporal.NewApplicationError(key+" provider transfer not final yet", transfer.ErrTypePending)
	}
	if err != nil {
		return "", a.failure(ctx, key, err)
	}
	return hash, nil
}

// RampFinish posts ramp_in once under "<key>:in", then, in one transaction, confirms the order with the provider's hash
// and writes ramp.completed. ramp_in comes first, like the scanner's post-then-mark, so a crash in between replays the
// ledger key; a retry after the commit writes no second event.
func (a *Activities) RampFinish(ctx context.Context, key, txHash string) error {
	o, act, err := a.at(ctx, key, Sent)
	if err != nil || !act {
		return err
	}
	if err := a.post(ctx, o, key+":in", "ramp_in", "treasury_usdc", "ramp_in_transit", map[string]any{"tx_hash": txHash}); err != nil {
		return err
	}
	now := a.Clock.Now()
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		_, err := db.New(tx).ConfirmRampOrder(ctx, db.ConfirmRampOrderParams{ProviderTxHash: &txHash, Now: now, IntentKey: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ev, err := outbox.Enveloped("transfer", key, "ramp.completed", now, otel.Traceparent(ctx),
			&eventsv1.RampCompleted{IntentKey: key, AmountMinor: o.AmountMinor, TxHash: txHash})
		if err != nil {
			return err
		}
		return outbox.Insert(ctx, tx, ev)
	})
}

// at reads the order and reports whether it is at step, the status this activity acts from. A later status means the
// step is done; a failed order ends the run with ErrTypeFailed.
func (a *Activities) at(ctx context.Context, key, step string) (db.RampOrder, bool, error) {
	o, err := db.New(a.Pool).GetRampOrder(ctx, key)
	if err != nil {
		return o, false, fmt.Errorf("ramp: order %s: %w", key, err)
	}
	switch {
	case o.Status == Failed:
		return o, false, failed(key, nil)
	case rank[o.Status] < rank[step]:
		return o, false, fmt.Errorf("ramp: order %s is %s, not yet %s", key, o.Status, step)
	}
	return o, o.Status == step, nil
}

func (a *Activities) advance(ctx context.Context, key, from, to string) error {
	_, err := db.New(a.Pool).AdvanceRampOrder(ctx, db.AdvanceRampOrderParams{ToStatus: to, Now: a.Clock.Now(), IntentKey: key, FromStatus: from})
	return err
}

// failure counts err when it is a provider failure (ErrFailed), and ends the run with ErrTypeFailed on the third.
// Anything else is returned as it is, for Temporal to retry uncounted. Each counted error is one bank or provider call
// (an injected mock failure included), so a retry that fails again counts again.
func (a *Activities) failure(ctx context.Context, key string, err error) error {
	if !errors.Is(err, ErrFailed) {
		return err
	}
	o, cerr := db.New(a.Pool).CountRampFailure(ctx, db.CountRampFailureParams{Now: a.Clock.Now(), IntentKey: key})
	if errors.Is(cerr, pgx.ErrNoRows) {
		return failed(key, err) // already final: only a failed order can be reached here
	}
	if cerr != nil {
		return cerr
	}
	if o.Status == Failed {
		return failed(key, err)
	}
	return fmt.Errorf("ramp: order %s failure %d: %w", key, o.Attempts, err)
}

func failed(key string, cause error) error {
	return temporal.NewNonRetryableApplicationError("ramp order "+key+" failed", ErrTypeFailed, cause)
}

// post posts the order's amount, debit to credit, under ledgerKey on the order's business date.
func (a *Activities) post(ctx context.Context, o db.RampOrder, ledgerKey, typ, debit, credit string, ref map[string]any) error {
	var reference *structpb.Struct
	if ref != nil {
		var err error
		if reference, err = structpb.NewStruct(ref); err != nil {
			return err
		}
	}
	_, err := a.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: ledgerKey, Type: typ, BusinessDate: o.BusinessDate.Format("2006-01-02"), Reference: reference,
		Entries: []*ledgerv1.Entry{
			{AccountCode: debit, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: o.AmountMinor},
			{AccountCode: credit, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: o.AmountMinor},
		},
	})
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
