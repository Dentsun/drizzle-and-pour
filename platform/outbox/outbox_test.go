package outbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
)

func TestInsertRejectsInvalidEventBeforeTouchingTheTransaction(t *testing.T) {
	valid := outbox.Event{
		ID: uuid.Must(uuid.NewV7()), AggregateType: "account", AggregateID: "acct-1",
		EventType: "account.created", Payload: []byte("x"),
	}
	cases := map[string]func(*outbox.Event){
		"nil id":                   func(e *outbox.Event) { e.ID = uuid.Nil },
		"empty aggregate id":       func(e *outbox.Event) { e.AggregateID = "" },
		"empty event type":         func(e *outbox.Event) { e.EventType = "" },
		"empty payload":            func(e *outbox.Event) { e.Payload = nil },
		"empty aggregate type":     func(e *outbox.Event) { e.AggregateType = "" },
		"aggregate type uppercase": func(e *outbox.Event) { e.AggregateType = "Account" },
		"aggregate type dot":       func(e *outbox.Event) { e.AggregateType = "ledger.account" },
		"aggregate type space":     func(e *outbox.Event) { e.AggregateType = "a b" },
		"aggregate type leading _": func(e *outbox.Event) { e.AggregateType = "_account" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := valid
			mutate(&e)
			// A nil tx panics if Insert reaches the table, so a clean error proves validation ran first.
			if err := outbox.Insert(context.Background(), nil, e); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestEnveloped_WrapsThePayloadInAnEnvelopeWithTheRowsID(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	e, err := outbox.Enveloped("account", "acct-1", "account.created", at, "00-aaaa-bbbb-01", &eventsv1.AccountCreated{AccountId: "acct-1", Mode: "usd"})
	if err != nil {
		t.Fatal(err)
	}
	if e.AggregateType != "account" || e.AggregateID != "acct-1" || e.EventType != "account.created" || e.Traceparent != "00-aaaa-bbbb-01" {
		t.Fatalf("event = %+v", e)
	}
	var env eventsv1.Envelope
	if err := proto.Unmarshal(e.Payload, &env); err != nil {
		t.Fatal(err)
	}
	if env.EventId != e.ID.String() || env.Type != "account.created" || env.AggregateId != "acct-1" || !env.OccurredAt.AsTime().Equal(at) {
		t.Fatalf("envelope = %v, want the row's ID, type, aggregate and time", &env)
	}
	var got eventsv1.AccountCreated
	if err := env.Payload.UnmarshalTo(&got); err != nil || got.AccountId != "acct-1" || got.Mode != "usd" {
		t.Fatalf("payload = %v (%v)", &got, err)
	}
}
