//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

// outboxRow is one committed event as Debezium would read it.
type outboxRow struct {
	Aggregate, Key, Type, Traceparent string
	Env                               *eventsv1.Envelope
}

// events returns every outbox row in commit order.
func (e *env) events(t *testing.T) []outboxRow {
	t.Helper()
	rows, err := e.db.Owner.Query(t.Context(), "select aggregate_type, aggregate_id, event_type, coalesce(traceparent, ''), payload from outbox order by id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var payload []byte
		if err := rows.Scan(&r.Aggregate, &r.Key, &r.Type, &r.Traceparent, &payload); err != nil {
			t.Fatal(err)
		}
		r.Env = &eventsv1.Envelope{}
		if err := proto.Unmarshal(payload, r.Env); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// eventsOfType is the rows of one event type, oldest first.
func (e *env) eventsOfType(t *testing.T, typ string) []outboxRow {
	t.Helper()
	var out []outboxRow
	for _, r := range e.events(t) {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

// payload unpacks the row's event into m.
func (r outboxRow) payload(t *testing.T, m proto.Message) {
	t.Helper()
	if err := r.Env.Payload.UnmarshalTo(m); err != nil {
		t.Fatal(err)
	}
}

// customer is a signed-up, logged-in customer with the ledger code of their main account.
type customer struct {
	AccountID uuid.UUID
	Token     string
	Code      string
}

func (e *env) newCustomer(t *testing.T, name string) customer {
	t.Helper()
	c := e.signUp(t, "key-"+name, name+"@example.com")
	return customer{AccountID: c.AccountId, Token: e.login(t, name+"@example.com"), Code: "customer:" + c.AccountId.String()}
}

func (e *env) issueCard(t *testing.T, c customer, key string) api.Card {
	t.Helper()
	var card api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", "/v1/accounts/"+c.AccountID.String()+"/cards", c.Token, key, "")), &card); err != nil {
		t.Fatal(err)
	}
	return card
}
