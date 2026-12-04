// Package outbox writes events into a service's outbox table inside the caller's transaction.
// Debezium turns each row into one Kafka record (ADR 0014); nothing here talks to Kafka.
package outbox

import (
	"context"
	"fmt"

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

// Insert adds e to the outbox in tx, so the event commits or rolls back with the caller's state change.
// An empty Traceparent is stored as NULL.
func Insert(ctx context.Context, tx pgx.Tx, e Event) error {
	_, err := tx.Exec(ctx,
		`insert into outbox (id, aggregate_type, aggregate_id, event_type, payload, traceparent)
		 values ($1, $2, $3, $4, $5, nullif($6, ''))`,
		e.ID, e.AggregateType, e.AggregateID, e.EventType, e.Payload, e.Traceparent)
	if err != nil {
		return fmt.Errorf("outbox: insert %s: %w", e.ID, err)
	}
	return nil
}
