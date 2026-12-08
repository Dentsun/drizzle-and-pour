//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox/outboxtest"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/accountstest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/server"
)

// collect reads n records from c, however many polls that takes, and fails on any more.
func collect(t *testing.T, c *kafka.Consumer, n int) []kafka.Record {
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

// The migrated accounts database runs behind the committed accounts connector: what the service commits arrives on the
// account, card, sub-account and bank topics keyed as the catalog says, with the type and traceparent as headers and the Envelope as
// the value.
func TestEvents_ReachKafkaThroughDebezium(t *testing.T) {
	stack := outboxtest.StartDB(t, "accounts", accountstest.Provision)
	outboxtest.RegisterConnectorAs(t, stack.ConnectURL, "outbox-accounts", "../../../../deploy/compose/debezium/outbox-accounts.json")
	appPool, err := pg.NewPool(context.Background(), accountstest.AppConfig(stack.Config))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(appPool.Close)
	fake, client := accountstest.StartFakeLedger(t)
	srv, err := server.New(appPool, client, &fakeTreasury{}, bytes.Repeat([]byte("k"), 32), testPANKey, []byte(testWebhookSecret), clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)), server.Edge{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler(func(context.Context) error { return nil }))
	t.Cleanup(ts.Close)
	e := &env{db: &accountstest.DB{Owner: stack.Pool}, ledger: fake, srv: srv, url: ts.URL}

	consumers := map[string]*kafka.Consumer{}
	for _, topic := range []string{"drizzle.account.v1", "drizzle.card.v1", "drizzle.subaccount.v1", "drizzle.bank.v1"} {
		c, err := kafka.NewConsumer(stack.Brokers, "accounts-it-"+topic, topic)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		consumers[topic] = c
	}

	alice := e.newCustomer(t, "alice")
	fake.Fund(t, alice.Code, 10000)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, err := http.NewRequest("POST", ts.URL+cardsPath(alice), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+alice.Token)
	req.Header.Set("Idempotency-Key", "card-1")
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var card api.Card
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("issue card = %d, %v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()
	e.mustDo(t, http.StatusOK, "PATCH", "/v1/cards/"+card.Id.String(), alice.Token, "", `{"status":"frozen"}`)
	subaccount := e.createSubaccount(t, http.StatusCreated, alice, botBody).Subaccount
	e.mustWebhook(t, depositBody("bt_kafka", alice.AccountID, 500), http.StatusOK, "applied")

	// Each record: topic, key and type from the catalog; the envelope agrees with the headers.
	want := map[string][]struct{ typ, key string }{
		"drizzle.account.v1":    {{"account.created", alice.AccountID.String()}},
		"drizzle.card.v1":       {{"card.created", card.Id.String()}, {"card.updated", card.Id.String()}},
		"drizzle.subaccount.v1": {{"subaccount.created", alice.AccountID.String()}},
		"drizzle.bank.v1":       {{"bank_transfer.applied", "bt_kafka"}},
	}
	for topic, wants := range want {
		recs := collect(t, consumers[topic], len(wants))
		for i, r := range recs {
			if r.Topic != topic || string(r.Key) != wants[i].key || r.Headers["type"] != wants[i].typ {
				t.Fatalf("%s record %d = topic %s key %s type %s, want key %s type %s", topic, i, r.Topic, r.Key, r.Headers["type"], wants[i].key, wants[i].typ)
			}
			var env eventsv1.Envelope
			if err := proto.Unmarshal(r.Value, &env); err != nil {
				t.Fatal(err)
			}
			if env.EventId != r.Headers["id"] || env.Type != r.Headers["type"] || env.AggregateId != wants[i].key {
				t.Fatalf("envelope %v disagrees with headers %v", &env, r.Headers)
			}
			if wants[i].typ == "card.created" && !strings.HasPrefix(r.Headers["traceparent"], "00-"+traceID+"-") {
				t.Fatalf("%s traceparent header = %q, want a child of the request's trace %s", wants[i].typ, r.Headers["traceparent"], traceID)
			}
			if env.Type == "subaccount.created" {
				var m eventsv1.SubaccountCreated
				if err := env.Payload.UnmarshalTo(&m); err != nil || m.Subaccount.SubaccountId != subaccount.Id.String() || m.Subaccount.Version != 1 || len(m.Subaccount.CardPanHmac) != 32 {
					t.Fatalf("subaccount.created = %v (%v)", &m, err)
				}
			}
		}
		outboxtest.ExpectSilence(t, consumers[topic], 3*time.Second)
	}
}
