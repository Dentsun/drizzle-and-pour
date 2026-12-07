package server

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	platformotel "github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// Outbox aggregate types, which pick the topics drizzle.account.v1, drizzle.card.v1, drizzle.subaccount.v1 and
// drizzle.bank.v1. Account and sub-account events are keyed by the account ID, card events by the card ID and bank events
// by the bank's ID, so each stream stays in order.
const (
	aggregateAccount    = "account"
	aggregateCard       = "card"
	aggregateSubaccount = "subaccount"
	aggregateBank       = "bank"
)

// publish writes one event to the outbox in tx, so it commits or rolls back with the state change. The trace is the
// one the request runs in.
func (s *Server) publish(ctx context.Context, tx pgx.Tx, aggregateType, aggregateID, eventType string, payload proto.Message) error {
	e, err := outbox.Enveloped(aggregateType, aggregateID, eventType, s.clock.Now(), platformotel.Traceparent(ctx), payload)
	if err != nil {
		return err
	}
	return outbox.Insert(ctx, tx, e)
}

// cardState is the card as policy needs it. ledgerAccountID is the account that pays for it.
func cardState(c db.Card, ledgerAccountID uuid.UUID) *eventsv1.CardState {
	return &eventsv1.CardState{
		CardId: c.ID.String(), AccountId: c.AccountID.String(), LedgerAccountId: ledgerAccountID.String(),
		PanHmac: c.PanHmac, Last4: c.Last4, Expiry: c.Expiry, Status: c.Status,
		PerTxnLimitMinor: c.PerTxnLimitMinor, DailyLimitMinor: c.DailyLimitMinor, BlockedMccs: c.BlockedMccs,
	}
}

// subaccountState is the sub-account as policy needs it, with its open card's HMAC and expiry; card is nil once the sub-account closed.
func subaccountState(a db.Subaccount, card *db.Card) *eventsv1.SubaccountState {
	st := &eventsv1.SubaccountState{
		SubaccountId: a.ID.String(), AccountId: a.AccountID.String(), Status: a.Status,
		PerTxnLimitMinor: a.PerTxnLimitMinor, DailyLimitMinor: a.DailyLimitMinor,
		BlockedMccs: a.BlockedMccs, AllowedMerchants: a.AllowedMerchants, Version: a.Version,
	}
	if a.LedgerAccountID != nil {
		st.LedgerAccountId = a.LedgerAccountID.String()
	}
	if a.ExpiresAt != nil {
		st.ExpiresAt = timestamppb.New(*a.ExpiresAt)
	}
	if card != nil {
		st.CardPanHmac, st.CardExpiry = card.PanHmac, card.Expiry
	}
	return st
}
