package outbox

import (
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
)

// Enveloped wraps payload in the Envelope every event travels in (ADR 0014) and returns it as an outbox row whose ID
// is the envelope's event ID. at is the event's occurred_at; traceparent may be empty.
func Enveloped(aggregateType, aggregateID, eventType string, at time.Time, traceparent string, payload proto.Message) (Event, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Event{}, err
	}
	body, err := anypb.New(payload)
	if err != nil {
		return Event{}, err
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{
		EventId: id.String(), Type: eventType, OccurredAt: timestamppb.New(at), AggregateId: aggregateID, Payload: body,
	})
	if err != nil {
		return Event{}, err
	}
	return Event{ID: id, AggregateType: aggregateType, AggregateID: aggregateID, EventType: eventType, Payload: raw, Traceparent: traceparent}, nil
}
