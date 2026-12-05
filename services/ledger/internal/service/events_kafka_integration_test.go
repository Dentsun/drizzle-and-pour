//go:build integration

package service_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox/outboxtest"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
)

// next collects n records, however many polls that takes.
func next(t *testing.T, c *kafka.Consumer, n int) []kafka.Record {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var out []kafka.Record
	for len(out) < n {
		recs, err := c.Poll(ctx)
		out = append(out, recs...)
		if err != nil {
			t.Fatalf("waiting for record %d of %d: %v", len(out)+1, n, err)
		}
	}
	if len(out) != n {
		t.Fatalf("got %d records, want %d: %+v", len(out), n, out)
	}
	return out
}

// The migrated ledger runs behind the committed Debezium connector: what the service commits arrives on the
// topics with the aggregate ID as key, the event name and ID as headers, and the Envelope as the value; what it rolls
// back does not arrive.
func TestEvents_ReachKafkaThroughDebezium(t *testing.T) {
	stack := outboxtest.Start(t, ledgertest.Provision)
	outboxtest.RegisterConnector(t, stack.ConnectURL, "../../../../deploy/compose/debezium/outbox.json")
	appPool, err := pg.NewPool(context.Background(), ledgertest.AppConfig(stack.Config))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(appPool.Close)
	client := serve(t, appPool)
	e := &env{client: client}
	ctx := ctxT(t)

	holds, err := kafka.NewConsumer(stack.Brokers, "ledger-it-hold", "drizzle.hold.v1")
	if err != nil {
		t.Fatal(err)
	}
	defer holds.Close()
	ledger, err := kafka.NewConsumer(stack.Brokers, "ledger-it-ledger", "drizzle.ledger.v1")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()

	if _, err := client.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: "customer:alice"}); err != nil {
		t.Fatal(err)
	}
	dep, err := e.post(ctx, "dep:1", "deposit_usdc", nil, debit("deposit_usdc", 1000), credit("customer:alice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	alice := dep.Transaction.Entries[1].AccountCode // customer:alice; its ID is on the balance
	bal, err := client.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: alice}})
	if err != nil {
		t.Fatal(err)
	}
	id := bal.Balance.AccountId
	if _, err := e.place(ctx, "hold:L1", id, "L1", 400); err != nil {
		t.Fatal(err)
	}
	clr, err := e.capture(ctx, "clr:L1", "L1", id, 1200, 0, true)
	if err != nil || !clr.Overdrawn {
		t.Fatalf("capture = %v, %v, want an overdrawn capture", clr, err)
	}
	if _, err := e.place(ctx, "hold:L2", id, "L2", 5000); err == nil { // refused: rolled back, publishes nothing
		t.Fatal("overspending place succeeded")
	}

	var wantTypes = map[string][]string{
		"drizzle.ledger.v1": {evTxPosted, evTxPosted, evOverdrawn},
		"drizzle.hold.v1":   {evHoldPlaced, evHoldReleased},
	}
	for topic, c := range map[string]*kafka.Consumer{"drizzle.ledger.v1": ledger, "drizzle.hold.v1": holds} {
		recs := next(t, c, len(wantTypes[topic]))
		for i, r := range recs {
			if r.Topic != topic || string(r.Key) != id || r.Headers["type"] != wantTypes[topic][i] {
				t.Fatalf("%s record %d = topic %s key %s type %s, want key %s type %s", topic, i, r.Topic, r.Key, r.Headers["type"], id, wantTypes[topic][i])
			}
			var env eventsv1.Envelope
			if err := proto.Unmarshal(r.Value, &env); err != nil {
				t.Fatal(err)
			}
			if env.EventId != r.Headers["id"] || env.Type != r.Headers["type"] || env.AggregateId != id {
				t.Fatalf("envelope %v disagrees with headers %v", &env, r.Headers)
			}
			var inDB bool
			err := stack.Pool.QueryRow(ctx, "select exists (select 1 from outbox where id = $1::uuid and event_type = $2)", env.EventId, env.Type).Scan(&inDB)
			if err != nil || !inDB {
				t.Fatalf("record %s is not an outbox row: %v", env.EventId, err)
			}
			switch env.Type {
			case evTxPosted:
				var m eventsv1.TransactionPosted
				if err := env.Payload.UnmarshalTo(&m); err != nil || (i == 0 && m.TransactionId != dep.Transaction.Id) || (i == 1 && m.TransactionId != clr.Transaction.Id) {
					t.Fatalf("transaction.posted %d = %v (%v)", i, &m, err)
				}
			case evOverdrawn:
				var m eventsv1.AccountOverdrawn
				if err := env.Payload.UnmarshalTo(&m); err != nil || m.TransactionId != clr.Transaction.Id || m.AvailableMinor != -200 {
					t.Fatalf("account.overdrawn = %v (%v)", &m, err)
				}
			case evHoldReleased:
				var m eventsv1.HoldReleased
				if err := env.Payload.UnmarshalTo(&m); err != nil || m.ReleasedMinor != 400 || m.Reason != reasonCaptured {
					t.Fatalf("hold.released = %v (%v)", &m, err)
				}
			}
		}
		outboxtest.ExpectSilence(t, c, 3*time.Second)
	}
}
