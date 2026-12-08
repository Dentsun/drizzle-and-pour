package service

import (
	"context"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// Outbox aggregate types, which pick the topics drizzle.hold.v1 and drizzle.ledger.v1.
const (
	aggregateHold   = "hold"
	aggregateLedger = "ledger"
)

// events are the outbox rows one database transaction will write. inTx inserts the pending ones after the state
// change succeeds and before the commit, so a call that fails or rolls back, or a replay that creates nothing, leaves
// none. Payloads are enveloped like every event that leaves a service (ADR 0014); occurred_at is database time.
type events struct {
	tx      pgx.Tx
	pending []outbox.Event
}

// write inserts the pending events now, so a call can leave its contended row for the last statement before the commit.
func (e *events) write(ctx context.Context) error {
	for _, ev := range e.pending {
		if err := outbox.Insert(ctx, e.tx, ev); err != nil {
			return err
		}
	}
	e.pending = nil
	return nil
}

func (e *events) add(aggregateType, aggregateID, eventType string, at time.Time, payload proto.Message) error {
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	body, err := anypb.New(payload)
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{
		EventId: id.String(), Type: eventType, OccurredAt: timestamppb.New(at), AggregateId: aggregateID, Payload: body,
	})
	if err != nil {
		return err
	}
	e.pending = append(e.pending, outbox.Event{ID: id, AggregateType: aggregateType, AggregateID: aggregateID, EventType: eventType, Payload: raw})
	return nil
}

func (e *events) holdPlaced(h db.Hold) error {
	return e.add(aggregateHold, h.AccountID.String(), "hold.placed", h.CreatedAt, &eventsv1.HoldPlaced{
		HoldId: h.ID.String(), LifecycleId: h.LifecycleID, AccountId: h.AccountID.String(),
		AmountMinor: h.AuthorizedMinor, ExpiresAt: timestamppb.New(h.ExpiresAt),
	})
}

// holdChanged takes the hold after the increment landed.
func (e *events) holdChanged(h db.Hold, incrementMinor int64, incrementKey string) error {
	return e.add(aggregateHold, h.AccountID.String(), "hold.changed", h.UpdatedAt, &eventsv1.HoldChanged{
		LifecycleId: h.LifecycleID, AccountId: h.AccountID.String(), IncrementMinor: incrementMinor,
		NewAmountMinor: h.HeldMinor, IncrementKey: incrementKey,
	})
}

// holdReleased takes the hold after the release; incrementKey is the voided increment's key, or empty. A release of nothing is no event.
func (e *events) holdReleased(h db.Hold, releasedMinor int64, reason eventsv1.HoldReleased_Reason, incrementKey string) error {
	if releasedMinor == 0 {
		return nil
	}
	return e.add(aggregateHold, h.AccountID.String(), "hold.released", h.UpdatedAt, &eventsv1.HoldReleased{
		LifecycleId: h.LifecycleID, AccountId: h.AccountID.String(), ReleasedMinor: releasedMinor,
		RemainingHeldMinor: h.HeldMinor, Reason: reason, IncrementKey: incrementKey,
	})
}

// transactionPosted is keyed by the first customer account among the entries, else the first entry's account.
func (e *events) transactionPosted(tx *ledgerv1.Transaction, entries []posting.Entry, accounts map[string]db.GetAccountsByCodesRow) error {
	payload := &eventsv1.TransactionPosted{TransactionId: tx.GetId(), Type: tx.GetType(), PostedAt: tx.GetCreatedAt()}
	key := accounts[entries[0].AccountCode].ID
	keyed := false
	for _, en := range entries {
		acct := accounts[en.AccountCode]
		if !keyed && posting.IsCustomerCode(acct.Code) {
			key, keyed = acct.ID, true
		}
		d := eventsv1.Direction_DIRECTION_CREDIT
		if en.Direction == posting.Debit {
			d = eventsv1.Direction_DIRECTION_DEBIT
		}
		payload.Entries = append(payload.Entries, &eventsv1.TransactionPosted_Entry{AccountId: acct.ID.String(), Direction: d, AmountMinor: en.Amount.Minor})
	}
	return e.add(aggregateLedger, key.String(), "transaction.posted", tx.GetCreatedAt().AsTime(), payload)
}

// reportOverdrawn reads the customer's balance after the posting (inside the posting's transaction, whose locks make
// it exact) and records account.overdrawn when available funds are below zero.
func reportOverdrawn(ctx context.Context, q *db.Queries, ev *events, tx *ledgerv1.Transaction, customerCode string) error {
	b, err := q.GetBalanceByCode(ctx, customerCode)
	if err != nil || b.PostedMinor >= b.HeldMinor {
		return err
	}
	available := b.PostedMinor - b.HeldMinor
	if b.PostedMinor < math.MinInt64+b.HeldMinor {
		available = math.MinInt64
	}
	return ev.add(aggregateLedger, b.ID.String(), "account.overdrawn", tx.GetCreatedAt().AsTime(), &eventsv1.AccountOverdrawn{
		AccountId: b.ID.String(), TransactionId: tx.GetId(), PostedMinor: b.PostedMinor, HeldMinor: b.HeldMinor, AvailableMinor: available,
	})
}
