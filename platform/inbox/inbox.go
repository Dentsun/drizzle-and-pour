// Package inbox makes a consumer safe against redelivery: an event's ID is recorded in the same database
// transaction as its effect, so an event is applied once however often Kafka delivers it (ADR 0024, ADR 0044).
//
// Every consuming service creates its own table in its own migration:
//
//	create table inbox (
//	  consumer     text        not null,
//	  event_id     uuid        not null,
//	  processed_at timestamptz not null default now(),
//	  primary key (consumer, event_id)
//	);
package inbox

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Inbox records the events one consumer has handled.
type Inbox struct {
	consumer string
}

// New returns the inbox of the named consumer. A service with several independent consumers gives each its own name.
func New(consumer string) Inbox { return Inbox{consumer: consumer} }

// Handle records eventID for the consumer in tx and then runs fn, so the record and fn's effect commit together
// or not at all. It reports whether fn ran: false means the event was handled before and nothing was done.
// The caller owns tx and must roll it back when Handle returns an error, which also removes the record.
//
// A redelivery that races the first delivery blocks on the primary key until the first transaction ends: after a
// commit it finds the record and skips, after a rollback it handles the event itself.
func (i Inbox) Handle(ctx context.Context, tx pgx.Tx, eventID uuid.UUID, fn func() error) (bool, error) {
	if eventID == uuid.Nil {
		return false, errors.New("inbox: nil event id")
	}
	tag, err := tx.Exec(ctx,
		`insert into inbox (consumer, event_id) values ($1, $2) on conflict do nothing`, i.consumer, eventID)
	if err != nil {
		return false, fmt.Errorf("inbox: record %s: %w", eventID, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := fn(); err != nil {
		return false, err
	}
	return true, nil
}
