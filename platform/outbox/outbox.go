// Package outbox writes events into a service's outbox table inside the caller's transaction.
// Debezium turns each row into one Kafka record (ADR 0014); nothing here talks to Kafka.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Event is one outbox row. ID is the consumer's dedupe key, AggregateType picks the topic
// (drizzle.<AggregateType>.v1) and AggregateID is the Kafka key. Payload is the raw protobuf bytes.
type Event struct {
	ID            uuid.UUID
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       []byte
	Traceparent   string
}

var topicFragment = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func (e Event) validate() error {
	switch {
	case e.ID == uuid.Nil:
		return errors.New("nil id")
	case !topicFragment.MatchString(e.AggregateType):
		return fmt.Errorf("aggregate type %q is not a topic fragment", e.AggregateType)
	case e.AggregateID == "":
		return errors.New("empty aggregate id")
	case e.EventType == "":
		return errors.New("empty event type")
	case len(e.Payload) == 0:
		return errors.New("empty payload")
	}
	return nil
}

// Insert adds e to the outbox in tx, so the event commits or rolls back with the caller's state change.
// It never commits. An invalid event is refused before tx is used. An empty Traceparent is stored as NULL.
func Insert(ctx context.Context, tx pgx.Tx, e Event) error {
	if err := e.validate(); err != nil {
		return fmt.Errorf("outbox: invalid event: %w", err)
	}
	_, err := tx.Exec(ctx,
		`insert into outbox (id, aggregate_type, aggregate_id, event_type, payload, traceparent)
		 values ($1, $2, $3, $4, $5, nullif($6, ''))`,
		e.ID, e.AggregateType, e.AggregateID, e.EventType, e.Payload, e.Traceparent)
	if err != nil {
		return fmt.Errorf("outbox: insert %s: %w", e.ID, err)
	}
	return nil
}
