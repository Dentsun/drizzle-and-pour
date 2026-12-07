//go:build integration

package server_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

func cardsPath(c customer) string { return "/v1/accounts/" + c.AccountID.String() + "/cards" }

func TestIssueCard_ReturnsTheNumberOnceWithDefaults(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	if _, _, header, err := e.doHeader("POST", cardsPath(c), c.Token, "card-2", ""); err != nil || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q (err %v), want no-store on a reply that carries a card number", header.Get("Cache-Control"), err)
	}
	if card.Number == nil || !pan.Valid(*card.Number) || !strings.HasPrefix(*card.Number, pan.Prefix) {
		t.Fatalf("number = %v, want a 16-digit Luhn-valid number with prefix %s", card.Number, pan.Prefix)
	}
	if card.Last4 != (*card.Number)[12:] || card.Status != api.CardStatusActive || card.PerTxnLimitMinor != 50000 || card.DailyLimitMinor != 200000 || len(card.BlockedMccs) != 0 {
		t.Fatalf("card = %+v", card)
	}
	if card.AccountId != c.AccountID || len(card.Expiry) != 4 || card.Expiry[:2] != "29" { // issued 2026-12, valid three years
		t.Fatalf("card = %+v, want this account and expiry 2912", card)
	}
	var stored []byte
	var last4 string
	if err := e.db.Owner.QueryRow(t.Context(), "select pan_hmac, last4 from cards where id = $1", card.Id).Scan(&stored, &last4); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, pan.Hash(testPANKey, *card.Number)) || last4 != card.Last4 {
		t.Fatalf("stored hmac %x last4 %s, want HMAC-SHA256 of the number under the key and its last four", stored, last4)
	}
}

func TestCardNumber_NeverStoredInClear(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	number := *card.Number
	e.mustDo(t, http.StatusCreated, "POST", cardsPath(c), c.Token, "card-1", "") // a replay must not store it either
	e.mustDo(t, http.StatusOK, "PATCH", "/v1/cards/"+card.Id.String(), c.Token, "", `{"status":"frozen"}`)

	forms := [][]byte{[]byte(number), []byte(hex.EncodeToString([]byte(number)))}
	for _, table := range []string{"customers", "accounts", "cards", "subaccounts", "idempotency_keys", "outbox"} {
		rows, err := e.db.Owner.Query(t.Context(), fmt.Sprintf("select t::text from %s t", table))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			for _, f := range forms {
				if strings.Contains(row, string(f)) {
					t.Errorf("table %s holds the card number: %.200s", table, row)
				}
			}
		}
		rows.Close()
	}
	for _, q := range []string{"select payload from outbox", "select reply from idempotency_keys where reply is not null"} {
		rows, err := e.db.Owner.Query(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var b []byte
			if err := rows.Scan(&b); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(b, []byte(number)) {
				t.Errorf("%q returns bytes holding the card number", q)
			}
		}
		rows.Close()
	}
}

func TestCardCreated_CarriesAccountAndLedgerAccountIDs(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	var ledgerID string
	if err := e.db.Owner.QueryRow(t.Context(), "select ledger_account_id::text from accounts where id = $1", c.AccountID).Scan(&ledgerID); err != nil {
		t.Fatal(err)
	}
	created := e.eventsOfType(t, "card.created")
	if len(created) != 1 || created[0].Aggregate != "card" || created[0].Key != card.Id.String() || created[0].Env.AggregateId != card.Id.String() {
		t.Fatalf("card.created events = %+v, want one keyed by the card ID on the card aggregate", created)
	}
	var ev eventsv1.CardCreated
	created[0].payload(t, &ev)
	got := ev.Card
	if got.CardId != card.Id.String() || got.AccountId != c.AccountID.String() || got.LedgerAccountId != ledgerID {
		t.Fatalf("card = %v, want the card, account and ledger account IDs (%s, %s)", got, c.AccountID, ledgerID)
	}
	if !bytes.Equal(got.PanHmac, pan.Hash(testPANKey, *card.Number)) || got.Last4 != card.Last4 || got.Expiry != card.Expiry || got.Status != "active" ||
		got.PerTxnLimitMinor != 50000 || got.DailyLimitMinor != 200000 {
		t.Fatalf("card = %v, want the HMAC, last four, expiry, status and default limits", got)
	}
}

func TestIssueCard_ReplayReturnsTheCardWithoutTheNumber(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	first := e.issueCard(t, c, "card-1")
	var again api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", cardsPath(c), c.Token, "card-1", "")), &again); err != nil {
		t.Fatal(err)
	}
	if again.Id != first.Id || again.Number != nil || again.Last4 != first.Last4 {
		t.Fatalf("replay = %+v, want card %s without the number", again, first.Id)
	}
}

func TestIssueCard_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	idempotencytest.Duplicate(t, func() (string, error) { return issueCardCall(e, c, "dup-key") })
	if e.count(t, "cards") != 1 || len(e.eventsOfType(t, "card.created")) != 1 {
		t.Fatalf("a repeated key made %d cards and %d card.created events, want 1 each", e.count(t, "cards"), len(e.eventsOfType(t, "card.created")))
	}
}

func TestIssueCard_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2) // a handler needing a second connection inside its transaction deadlocks here
	c := e.newCustomer(t, "alice")
	idempotencytest.Concurrent(t, 8, func() (string, error) { return issueCardCall(e, c, "conc-key") })
	if e.count(t, "cards") != 1 || len(e.eventsOfType(t, "card.created")) != 1 {
		t.Fatalf("concurrent requests with one key made %d cards and %d card.created events, want 1 each", e.count(t, "cards"), len(e.eventsOfType(t, "card.created")))
	}
}

// issueCardCall returns the card's ID, which a replay shares with the first reply; the number does not.
func issueCardCall(e *env, c customer, key string) (string, error) {
	status, body, err := e.do("POST", cardsPath(c), c.Token, key, "")
	if err != nil || status != http.StatusCreated {
		return "", fmt.Errorf("issue card: %d %s %v", status, body, err)
	}
	var card api.Card
	if err := json.Unmarshal([]byte(body), &card); err != nil {
		return "", err
	}
	return card.Id.String(), nil
}

func TestIssueCard_DifferentKeysIssueDifferentCards(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	a, b := e.issueCard(t, c, "card-a"), e.issueCard(t, c, "card-b")
	if a.Id == b.Id || *a.Number == *b.Number {
		t.Fatalf("two keys gave one card: %+v %+v", a, b)
	}
	if e.count(t, "cards") != 2 {
		t.Fatalf("%d cards, want 2", e.count(t, "cards"))
	}
}

func TestIssueCard_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	for name, tc := range map[string]struct {
		path, bearer, key string
		want              int
	}{
		"no token":                   {cardsPath(alice), "", "k", http.StatusUnauthorized},
		"no key":                     {cardsPath(alice), alice.Token, "", http.StatusBadRequest},
		"key with a space":           {cardsPath(alice), alice.Token, "has space", http.StatusBadRequest},
		"another customer's account": {cardsPath(bob), alice.Token, "k", http.StatusNotFound},
		"unknown account":            {"/v1/accounts/00000000-0000-4000-8000-000000000000/cards", alice.Token, "k", http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			status, body, err := e.do("POST", tc.path, tc.bearer, tc.key, "")
			if err != nil || status != tc.want {
				t.Fatalf("= %d %s %v, want %d", status, body, err, tc.want)
			}
		})
	}
	if e.count(t, "cards") != 0 || len(e.eventsOfType(t, "card.created")) != 0 {
		t.Fatal("a refused request left a card or an event")
	}
	// The same body for a foreign and an unknown account: nothing reveals which exists.
	_, foreign, _ := e.do("POST", cardsPath(bob), alice.Token, "k", "")
	_, unknown, _ := e.do("POST", "/v1/accounts/00000000-0000-4000-8000-000000000000/cards", alice.Token, "k", "")
	if foreign != unknown {
		t.Fatalf("foreign %s differs from unknown %s", foreign, unknown)
	}
}

func TestEvent_WrittenInSameTransaction(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	// Equal xmin means the same writing transaction.
	var n int
	err := e.db.Owner.QueryRow(t.Context(), `
		select count(*) from cards c
		  join outbox o on o.event_type = 'card.created' and o.aggregate_id = c.id::text
		  join idempotency_keys k on k.key = 'card-1' and k.reply is not null
		 where c.id = $1 and c.xmin = o.xmin and o.xmin = k.xmin`, card.Id).Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("card, event and stored reply in one transaction = %d (%v), want 1", n, err)
	}
}

func TestEvent_RollbackLeavesNoEvent(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	before := len(e.events(t)) // the sign-up's account.created
	// Storing the reply is the last write before the commit; taking away the grant makes it fail after the card and
	// its event are written, so everything must roll back.
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update on idempotency_keys from accounts_app"); err != nil {
		t.Fatal(err)
	}
	status, body, err := e.do("POST", cardsPath(c), c.Token, "card-1", "")
	if err != nil || status != http.StatusInternalServerError {
		t.Fatalf("issue card = %d %s %v, want 500", status, body, err)
	}
	if e.count(t, "cards") != 0 || len(e.events(t)) != before {
		t.Fatalf("%d cards, %d events (was %d): a failed request must leave neither", e.count(t, "cards"), len(e.events(t)), before)
	}
}

func TestEvent_CarriesTheRequestsTrace(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, err := http.NewRequest("POST", e.url+cardsPath(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Idempotency-Key", "card-1")
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	created := e.eventsOfType(t, "card.created")
	if len(created) != 1 || !strings.HasPrefix(created[0].Traceparent, "00-"+traceID+"-") {
		t.Fatalf("traceparent = %q, want a child of trace %s", created[0].Traceparent, traceID)
	}
}

func TestGetCard_ShowsLastFourAndNoNumber(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	card := e.issueCard(t, alice, "card-1")
	var got api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/cards/"+card.Id.String(), alice.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	if got.Id != card.Id || got.Number != nil || got.Last4 != card.Last4 {
		t.Fatalf("GET card = %+v", got)
	}
	e.mustDo(t, http.StatusNotFound, "GET", "/v1/cards/"+card.Id.String(), bob.Token, "", "")
	e.mustDo(t, http.StatusNotFound, "GET", "/v1/cards/00000000-0000-4000-8000-000000000000", alice.Token, "", "")
}

func patchCard(t *testing.T, e *env, c customer, card api.Card, body string) api.Card {
	t.Helper()
	var got api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", "/v1/cards/"+card.Id.String(), c.Token, "", body)), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestUpdateCard_FreezeLimitsAndBlockedCategories_PublishCardUpdated(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")

	got := patchCard(t, e, c, card, `{"status":"frozen","per_txn_limit_minor":2500,"daily_limit_minor":9000,"blocked_mccs":["7995","5967","7995"]}`)
	if got.Status != api.CardStatusFrozen || got.PerTxnLimitMinor != 2500 || got.DailyLimitMinor != 9000 || strings.Join(got.BlockedMccs, ",") != "5967,7995" {
		t.Fatalf("patched card = %+v", got)
	}
	updated := e.eventsOfType(t, "card.updated")
	if len(updated) != 1 || updated[0].Key != card.Id.String() {
		t.Fatalf("card.updated events = %d, want 1 keyed by the card ID", len(updated))
	}
	var ev eventsv1.CardUpdated
	updated[0].payload(t, &ev)
	if ev.Card.Status != "frozen" || ev.Card.PerTxnLimitMinor != 2500 || ev.Card.DailyLimitMinor != 9000 || strings.Join(ev.Card.BlockedMccs, ",") != "5967,7995" ||
		ev.Card.AccountId != c.AccountID.String() || ev.Card.LedgerAccountId == "" || !bytes.Equal(ev.Card.PanHmac, pan.Hash(testPANKey, *card.Number)) {
		t.Fatalf("event card = %v, want the whole card, so policy needs no other event", ev.Card)
	}

	// Unfreeze and clear the list: absent fields stay, an empty list clears.
	got = patchCard(t, e, c, card, `{"status":"active","blocked_mccs":[]}`)
	if got.Status != api.CardStatusActive || got.PerTxnLimitMinor != 2500 || len(got.BlockedMccs) != 0 {
		t.Fatalf("second patch = %+v", got)
	}
	if n := len(e.eventsOfType(t, "card.updated")); n != 2 {
		t.Fatalf("%d card.updated events, want 2", n)
	}
}

func TestUpdateCard_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	idempotencytest.Duplicate(t, func() (string, error) {
		return patchCardCall(e, c, card, `{"status":"frozen","per_txn_limit_minor":100}`)
	})
	if n := len(e.eventsOfType(t, "card.updated")); n != 1 {
		t.Fatalf("a repeated patch published %d card.updated events, want 1", n)
	}
}

func TestUpdateCard_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		return patchCardCall(e, c, card, `{"status":"frozen","daily_limit_minor":777}`)
	})
	if n := len(e.eventsOfType(t, "card.updated")); n != 1 {
		t.Fatalf("concurrent identical patches published %d card.updated events, want 1", n)
	}
}

func patchCardCall(e *env, c customer, card api.Card, body string) (string, error) {
	status, reply, err := e.do("PATCH", "/v1/cards/"+card.Id.String(), c.Token, "", body)
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("patch card: %d %s %v", status, reply, err)
	}
	return reply, nil
}

func TestUpdateCard_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	card := e.issueCard(t, alice, "card-1")
	path := "/v1/cards/" + card.Id.String()
	for name, tc := range map[string]struct {
		bearer, body string
		want         int
	}{
		"status closed":      {alice.Token, `{"status":"closed"}`, http.StatusBadRequest},
		"zero limit":         {alice.Token, `{"per_txn_limit_minor":0}`, http.StatusBadRequest},
		"limit over DE4":     {alice.Token, `{"daily_limit_minor":1000000000000}`, http.StatusBadRequest},
		"short category":     {alice.Token, `{"blocked_mccs":["795"]}`, http.StatusBadRequest},
		"letter category":    {alice.Token, `{"blocked_mccs":["79a5"]}`, http.StatusBadRequest},
		"unknown field":      {alice.Token, `{"number":"1"}`, http.StatusBadRequest},
		"not json":           {alice.Token, `nope`, http.StatusBadRequest},
		"another's card":     {bob.Token, `{"status":"frozen"}`, http.StatusNotFound},
		"no token":           {"", `{"status":"frozen"}`, http.StatusUnauthorized},
		"empty body is fine": {alice.Token, `{}`, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			status, body, err := e.do("PATCH", path, tc.bearer, "", tc.body)
			if err != nil || status != tc.want {
				t.Fatalf("= %d %s %v, want %d", status, body, err, tc.want)
			}
		})
	}
	if n := len(e.eventsOfType(t, "card.updated")); n != 0 {
		t.Fatalf("%d card.updated events, want none: no accepted request changed anything", n)
	}
}
