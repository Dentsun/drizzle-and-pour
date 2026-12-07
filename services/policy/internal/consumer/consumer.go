// Package consumer builds policy's read model and frees its reservations from the events other services publish.
package consumer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/reservations"
)

// Name is policy's inbox consumer name and its Kafka consumer group.
const Name = "policy"

// Topics are the topics policy reads. It does not read drizzle.account.v1: a card event carries the account and the
// ledger account it needs, and a sub-account event the same, so a spender never waits for another topic (ADR 0044).
var Topics = []string{"drizzle.card.v1", "drizzle.subaccount.v1", "drizzle.hold.v1"}

// Consumer applies events to the policy database.
type Consumer struct {
	pool  *pgxpool.Pool
	inbox inbox.Inbox
}

// New returns a Consumer over a pool that connects as policy_app.
func New(pool *pgxpool.Pool) *Consumer { return &Consumer{pool: pool, inbox: inbox.New(Name)} }

// Handle is a kafka.Handler: it decodes the record's Envelope and applies the event in one transaction with its inbox
// row. An event type policy has no use for (hold.placed, hold.changed, every other topic's events) is skipped.
func (c *Consumer) Handle(ctx context.Context, r kafka.Record) error {
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Value, &env); err != nil {
		return kafka.Permanent(fmt.Errorf("decode envelope at %s[%d]@%d: %w", r.Topic, r.Partition, r.Offset, err))
	}
	eventID, err := uuid.Parse(env.GetEventId())
	if err != nil {
		return kafka.Permanent(fmt.Errorf("event id %q: %w", env.GetEventId(), err))
	}
	var (
		msg   proto.Message
		apply func(ctx context.Context, q *db.Queries) error
	)
	switch env.GetType() {
	case "card.created":
		m := &eventsv1.CardCreated{}
		msg, apply = m, func(ctx context.Context, q *db.Queries) error { return insertCard(ctx, q, m.GetCard()) }
	case "card.updated":
		m := &eventsv1.CardUpdated{}
		msg, apply = m, func(ctx context.Context, q *db.Queries) error { return upsertCard(ctx, q, m.GetCard()) }
	case "subaccount.created":
		m := &eventsv1.SubaccountCreated{}
		msg, apply = m, func(ctx context.Context, q *db.Queries) error { return upsertSubaccount(ctx, q, m.GetSubaccount()) }
	case "subaccount.updated":
		m := &eventsv1.SubaccountUpdated{}
		msg, apply = m, func(ctx context.Context, q *db.Queries) error { return upsertSubaccount(ctx, q, m.GetSubaccount()) }
	case "hold.released":
		m := &eventsv1.HoldReleased{}
		msg, apply = m, func(ctx context.Context, q *db.Queries) error { return reservations.ApplyHoldReleased(ctx, q, m) }
	default:
		return nil
	}
	if err := env.GetPayload().UnmarshalTo(msg); err != nil {
		return kafka.Permanent(fmt.Errorf("decode %s payload: %w", env.GetType(), err))
	}
	return classify(pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		_, err := c.inbox.Handle(ctx, tx, eventID, func() error { return apply(ctx, db.New(tx)) })
		return err
	}))
}

// classify marks the failures a retry cannot fix: an event the database refuses by a constraint (SQLSTATE class 23)
// one with a reason policy does not know, or a reservation that disagrees with the counter. Everything else, such as a lost connection, is left to be retried.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") || errors.Is(err, reservations.ErrUnknownReason) || errors.Is(err, reservations.ErrCounterDrift) {
		return kafka.Permanent(err)
	}
	return err
}
