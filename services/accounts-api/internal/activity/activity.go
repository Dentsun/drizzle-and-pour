// Package activity turns the card events of drizzle.auth.v1 into what accounts-api shows about a sub-account: its
// merchant labels, the time of its last use and its transactions per UTC day (ADR 0096).
package activity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// Name is accounts-api's inbox consumer name and its Kafka consumer group.
const Name = "accounts-api"

// Topics are the topics accounts-api reads.
var Topics = []string{"drizzle.auth.v1"}

// Consumer records card authorizations.
type Consumer struct {
	pool  *pgxpool.Pool
	inbox inbox.Inbox
}

// New returns a Consumer over a pool that connects as accounts_app.
func New(pool *pgxpool.Pool) *Consumer { return &Consumer{pool: pool, inbox: inbox.New(Name)} }

// Handle is a kafka.Handler: it records a card.authorized event in one transaction with its inbox row, so a redelivery
// changes nothing. Declines, reversals and every other type are skipped.
//
// Each lifecycle counts once: an incremental authorization is another event on the same lifecycle, and only the insert
// of the lifecycle's label tells a new transaction from an increment. Every event moves last-used forward.
func (c *Consumer) Handle(ctx context.Context, r kafka.Record) error {
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Value, &env); err != nil {
		return kafka.Permanent(fmt.Errorf("decode envelope at %s[%d]@%d: %w", r.Topic, r.Partition, r.Offset, err))
	}
	if env.GetType() != "card.authorized" {
		return nil
	}
	eventID, err := uuid.Parse(env.GetEventId())
	if err != nil {
		return kafka.Permanent(fmt.Errorf("event id %q: %w", env.GetEventId(), err))
	}
	var ev eventsv1.CardAuthorized
	if err := env.GetPayload().UnmarshalTo(&ev); err != nil {
		return kafka.Permanent(fmt.Errorf("decode card.authorized payload: %w", err))
	}
	ledgerID, err := uuid.Parse(ev.GetLedgerAccountId())
	if err != nil {
		return kafka.Permanent(fmt.Errorf("ledger account id %q: %w", ev.GetLedgerAccountId(), err))
	}
	occurred := env.GetOccurredAt().AsTime().UTC()
	return classify(pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		_, err := c.inbox.Handle(ctx, tx, eventID, func() error {
			q := db.New(tx)
			var subaccount *uuid.UUID
			switch id, err := q.SubaccountIDByLedgerAccount(ctx, &ledgerID); {
			case err == nil:
				subaccount = &id
			case !errors.Is(err, pgx.ErrNoRows): // no row is a main-account card: it gets a label and no activity
				return err
			}
			_, err := q.InsertLabel(ctx, db.InsertLabelParams{LifecycleID: ev.GetLifecycleId(), MerchantName: ev.GetMerchantName(), SubaccountID: subaccount})
			newTransaction := int32(1)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				newTransaction = 0
			case err != nil:
				return err
			}
			if subaccount == nil {
				return nil
			}
			return q.TouchActivity(ctx, db.TouchActivityParams{
				SubaccountID: *subaccount, Day: pgtype.Date{Time: occurred.Truncate(24 * time.Hour), Valid: true}, NewTransactions: newTransaction, At: occurred,
			})
		})
		return err
	}))
}

// classify marks an event the database refuses by a constraint (SQLSTATE class 23) as one a retry cannot fix.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") {
		return kafka.Permanent(err)
	}
	return err
}
