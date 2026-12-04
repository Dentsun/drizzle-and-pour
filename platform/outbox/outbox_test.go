package outbox_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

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
