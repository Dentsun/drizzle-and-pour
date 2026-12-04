//go:build integration

package outbox_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox/outboxtest"
)

// The outbox and inbox tables exactly as every service creates them.
const schema = `
create table outbox (
  id uuid primary key, aggregate_type text not null, aggregate_id text not null,
  event_type text not null, payload bytea not null, traceparent text,
  created_at timestamptz not null default now()
);
create table inbox (
  consumer text not null, event_id uuid not null, processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);`

const (
	connectorFile = "../../deploy/compose/debezium/outbox.json"
	rawTopic      = "ledger.public.outbox"
)

// startStack runs the shared stack with the outbox and inbox tables exactly as every service creates them.
func startStack(t *testing.T) outboxtest.Stack {
	t.Helper()
	return outboxtest.Start(t, func(ctx context.Context, owner *pgxpool.Pool) error {
		_, err := owner.Exec(ctx, schema)
		return err
	})
}

func envelope(t *testing.T, id uuid.UUID, typ, aggregateID string) []byte {
	t.Helper()
	payload, err := anypb.New(wrapperspb.String("hello"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&eventsv1.Envelope{
		EventId: id.String(), Type: typ, OccurredAt: timestamppb.Now(), AggregateId: aggregateID, Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func insertAndCommit(t *testing.T, s outboxtest.Stack, e outbox.Event) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.Insert(ctx, tx, e); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestOutboxRowBecomesKafkaRecord(t *testing.T) {
	s := startStack(t)
	outboxtest.RegisterConnector(t, s.ConnectURL, connectorFile)

	c, err := kafka.NewConsumer(s.Brokers, "outbox-it", "drizzle.account.v1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	t.Run("rolled back transaction publishes nothing", func(t *testing.T) {
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = outbox.Insert(ctx, tx, outbox.Event{
			ID: uuid.Must(uuid.NewV7()), AggregateType: "account", AggregateID: "acct-rolled-back",
			EventType: "account.created", Payload: []byte("never"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		outboxtest.ExpectSilence(t, c, 10*time.Second)
	})

	id := uuid.Must(uuid.NewV7())
	const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	payload := envelope(t, id, "account.created", "acct-1")

	t.Run("committed row arrives with key, headers and raw bytes", func(t *testing.T) {
		insertAndCommit(t, s, outbox.Event{
			ID: id, AggregateType: "account", AggregateID: "acct-1",
			EventType: "account.created", Payload: payload, Traceparent: traceparent,
		})
		r := outboxtest.ExpectRecord(t, c)
		t.Logf("record: topic=%s key=%s headers=%v value=%d bytes", r.Topic, r.Key, r.Headers, len(r.Value))

		if r.Topic != "drizzle.account.v1" || string(r.Key) != "acct-1" {
			t.Fatalf("topic %q key %q", r.Topic, r.Key)
		}
		for k, want := range map[string]string{"id": id.String(), "type": "account.created", "traceparent": traceparent} {
			if got := r.Headers[k]; got != want {
				t.Errorf("header %s = %q, want %q", k, got, want)
			}
		}
		if !bytes.Equal(r.Value, payload) {
			t.Fatalf("value is not the raw payload bytes")
		}
		var got eventsv1.Envelope
		if err := proto.Unmarshal(r.Value, &got); err != nil {
			t.Fatal(err)
		}
		var want eventsv1.Envelope
		if err := proto.Unmarshal(payload, &want); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(&got, &want) {
			t.Fatalf("envelope differs: got %v want %v", &got, &want)
		}
	})

	t.Run("row without traceparent still publishes", func(t *testing.T) {
		id2 := uuid.Must(uuid.NewV7())
		insertAndCommit(t, s, outbox.Event{
			ID: id2, AggregateType: "account", AggregateID: "acct-2",
			EventType: "account.created", Payload: envelope(t, id2, "account.created", "acct-2"),
		})
		r := outboxtest.ExpectRecord(t, c)
		t.Logf("record: key=%s headers=%v", r.Key, r.Headers)
		if string(r.Key) != "acct-2" || r.Headers["id"] != id2.String() || r.Headers["traceparent"] != "" {
			t.Fatalf("key %q headers %v", r.Key, r.Headers)
		}
	})

	t.Run("prune delete leaves no record or tombstone and the connector keeps running", func(t *testing.T) {
		raw, err := kafka.NewConsumer(s.Brokers, "outbox-it-raw", rawTopic)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()

		if _, err := s.Pool.Exec(ctx, "delete from outbox"); err != nil {
			t.Fatal(err)
		}
		outboxtest.ExpectSilence(t, c, 10*time.Second)

		// WAL order puts the delete (and any tombstone) ahead of this insert, so once the insert
		// has arrived the raw topic would already hold anything the delete produced.
		id3 := uuid.Must(uuid.NewV7())
		insertAndCommit(t, s, outbox.Event{
			ID: id3, AggregateType: "account", AggregateID: "acct-3",
			EventType: "account.created", Payload: envelope(t, id3, "account.created", "acct-3"),
		})
		if r := outboxtest.ExpectRecord(t, c); string(r.Key) != "acct-3" {
			t.Fatalf("record after prune has key %q, want acct-3", r.Key)
		}
		outboxtest.ExpectSilence(t, raw, 5*time.Second)

		st, err := outboxtest.GetConnectorStatus(s.ConnectURL)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Running() {
			t.Fatalf("connector not running after the delete: %+v", st)
		}
	})
}
