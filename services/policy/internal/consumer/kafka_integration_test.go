//go:build integration

package consumer_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox/outboxtest"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
)

// Records on the real topics reach the read model through the real loop: a redelivered card.created leaves one spender,
// a record that cannot be decoded goes to drizzle.card.v1.dlq after five attempts and does not stall the card behind it.
func TestRun_FromKafka_ReadModelDeduplicatesAndPoisonGoesToTheDeadLetterTopic(t *testing.T) {
	stack := outboxtest.StartDB(t, "policy", policytest.Provision)
	appPool, err := pg.NewPool(context.Background(), policytest.AppConfig(stack.Config))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(appPool.Close)

	producer, err := kgo.NewClient(kgo.SeedBrokers(stack.Brokers...), kgo.AllowAutoTopicCreation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(producer.Close)
	send := func(key string, value []byte) {
		t.Helper()
		if err := producer.ProduceSync(context.Background(), &kgo.Record{Topic: "drizzle.card.v1", Key: []byte(key), Value: value}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	first, second := cardState(uuid.NewString()), cardState(uuid.NewString())
	created := newEvent(t, "card.created", &eventsv1.CardCreated{Card: first})
	send(first.CardId, created.record.Value)
	send(first.CardId, created.record.Value) // the same event again
	send(first.CardId, []byte{0xff, 0xff, 0xff})
	send(second.CardId, newEvent(t, "card.created", &eventsv1.CardCreated{Card: second}).record.Value)

	in, err := kafka.NewConsumer(stack.Brokers, consumer.Name, consumer.Topics...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- kafka.Run(ctx, in, consumer.New(appPool).Handle) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	deadline := time.Now().Add(90 * time.Second)
	for {
		var n int
		if err := stack.Pool.QueryRow(ctx, `select count(*) from spenders`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 2 {
			break
		}
		if time.Now().After(deadline) || n > 2 {
			t.Fatalf("%d spenders, want 2", n)
		}
		time.Sleep(500 * time.Millisecond)
	}

	dlq, err := kafka.NewConsumer(stack.Brokers, "dlq-reader", "drizzle.card.v1"+kafka.DeadLetterSuffix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dlq.Close)
	rec := outboxtest.ExpectRecord(t, dlq)
	if string(rec.Key) != first.CardId || len(rec.Value) != 3 || rec.Headers["dlq-error"] == "" {
		t.Fatalf("dead letter = %+v, want the poison record under its key with the error", rec)
	}
}
