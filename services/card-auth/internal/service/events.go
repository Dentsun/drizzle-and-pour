package service

import (
	"context"
	"time"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
)

const (
	eventAggregate = "auth"
	typeAuthorized = "card.authorized"
	typeDeclined   = "card.declined"
	typeReversed   = "card.reversed"
)

// authEvent is card.authorized for an approval and card.declined for anything else. It is keyed by the account, or
// by the lifecycle when the decline came before the card was resolved (an unknown card, an invalid amount).
func authEvent(ctx context.Context, at time.Time, r *request, d decision) (outbox.Event, error) {
	key := d.accountID
	if key == "" {
		key = r.lifecycle
	}
	tp := otel.Traceparent(ctx)
	if d.code == codeApproved {
		return outbox.Enveloped(eventAggregate, key, typeAuthorized, at, tp, &eventsv1.CardAuthorized{
			LifecycleId: r.lifecycle, AccountId: d.accountID, LedgerAccountId: d.ledgerAccountID, Stan: r.stan, AmountMinor: r.amount,
			Currency: r.currency, Mcc: r.mcc, MerchantId: r.merchantID, MerchantName: r.merchantName, ResponseCode: d.code,
			ApprovalCode: d.approvalCode, HoldId: d.holdID,
		})
	}
	return outbox.Enveloped(eventAggregate, key, typeDeclined, at, tp, &eventsv1.CardDeclined{
		LifecycleId: r.lifecycle, AccountId: d.accountID, LedgerAccountId: d.ledgerAccountID, Stan: r.stan, AmountMinor: r.amount,
		Currency: r.currency, Mcc: r.mcc, MerchantId: r.merchantID, MerchantName: r.merchantName, ResponseCode: d.code,
	})
}

// reversalEvent is card.reversed, keyed by the account of the lifecycle's approved authorization.
func reversalEvent(ctx context.Context, at time.Time, r *request, accountID, ledgerAccountID string, released int64) (outbox.Event, error) {
	return outbox.Enveloped(eventAggregate, accountID, typeReversed, at, otel.Traceparent(ctx), &eventsv1.CardReversed{
		LifecycleId: r.lifecycle, AccountId: accountID, LedgerAccountId: ledgerAccountID, Stan: r.stan, Currency: r.currency,
		Mcc: r.mcc, MerchantId: r.merchantID, MerchantName: r.merchantName, ResponseCode: codeApproved,
		ReleasedMinor: released, NewTotalMinor: r.newTotal,
	})
}
