//go:build integration

package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

func subaccountsPath(c customer) string {
	return "/v1/accounts/" + c.AccountID.String() + "/sub-accounts"
}

func subaccountPath(a api.Subaccount) string { return "/v1/sub-accounts/" + a.Id.String() }

// subCode is the ledger code of the sub-account, which keeps the stored shape.
func subCode(c customer, a api.Subaccount) string { return c.Code + ":agent:" + a.Id.String() }

// funded is a customer with posted funds on the main account.
func (e *env) funded(t *testing.T, name string, minor int64) customer {
	t.Helper()
	c := e.newCustomer(t, name)
	e.ledger.Fund(t, c.Code, minor)
	return c
}

func decodeSubaccount(t *testing.T, body string) api.SubaccountWithCard {
	t.Helper()
	var got api.SubaccountWithCard
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return got
}

// createSubaccount creates a sub-account and returns the reply.
func (e *env) createSubaccount(t *testing.T, want int, c customer, body string) api.SubaccountWithCard {
	t.Helper()
	return decodeSubaccount(t, e.mustDo(t, want, "POST", subaccountsPath(c), c.Token, "", body))
}

func (e *env) getSubaccount(t *testing.T, c customer, a api.Subaccount) api.Subaccount {
	t.Helper()
	var got api.Subaccount
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", subaccountPath(a), c.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

const botBody = `{"name":"Shopper","reference":"bot-1","per_txn_limit_minor":2000,"daily_limit_minor":5000,"blocked_mccs":["7995"],"allowed_merchants":["SHOP3","ACME "],"opening_allocation_minor":4000}`

func TestCreateSubaccount_CreatesSubAccountCardAndPublishesSubaccountCreated(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	got := e.createSubaccount(t, http.StatusCreated, c, botBody)
	a, card := got.Subaccount, got.Card

	if a.Status != api.SubaccountStatusActive || a.Version != 1 || a.AccountId != c.AccountID || a.Allocation.Status != api.Allocated || a.Allocation.RequestedMinor != 4000 {
		t.Fatalf("sub-account = %+v", a)
	}
	if strings.Join(a.AllowedMerchants, ",") != "ACME,SHOP3" || a.PerTxnLimitMinor != 2000 || a.DailyLimitMinor != 5000 {
		t.Fatalf("sub-account rules = %+v, want trimmed, sorted merchants and the given limits", a)
	}
	if card == nil || card.Number == nil || !pan.Valid(*card.Number) {
		t.Fatalf("card = %+v, want a card with its number", card)
	}
	if e.ledger.PostedBalance(t, c.Code) != 6000 || e.ledger.PostedBalance(t, subCode(c, a)) != 4000 {
		t.Fatalf("balances main %d sub %d, want 6000 and 4000", e.ledger.PostedBalance(t, c.Code), e.ledger.PostedBalance(t, subCode(c, a)))
	}
	if bal := e.getSubaccount(t, c, a).Balance; bal == nil || bal.PostedMinor != 4000 || bal.AvailableMinor != 4000 {
		t.Fatalf("GET sub-account balance = %+v, want 4000", bal)
	}

	created := e.eventsOfType(t, "subaccount.created")
	if len(created) != 1 || created[0].Aggregate != "subaccount" || created[0].Key != c.AccountID.String() {
		t.Fatalf("subaccount.created events = %+v, want one keyed by the account ID on the sub-account aggregate", created)
	}
	var ev eventsv1.SubaccountCreated
	created[0].payload(t, &ev)
	st := ev.Subaccount
	var subID string
	if err := e.db.Owner.QueryRow(t.Context(), "select ledger_account_id::text from subaccounts where id = $1", a.Id).Scan(&subID); err != nil {
		t.Fatal(err)
	}
	if st.SubaccountId != a.Id.String() || st.AccountId != c.AccountID.String() || st.LedgerAccountId != subID || st.Status != "active" || st.Version != 1 ||
		st.PerTxnLimitMinor != 2000 || st.DailyLimitMinor != 5000 || strings.Join(st.AllowedMerchants, ",") != "ACME,SHOP3" || strings.Join(st.BlockedMccs, ",") != "7995" ||
		!bytes.Equal(st.CardPanHmac, pan.Hash(testPANKey, *card.Number)) || st.CardExpiry != card.Expiry {
		t.Fatalf("sub-account event = %v, want the ID, status, rules, version, sub-account, card HMAC and expiry", st)
	}
}

func TestCards_SubaccountCardUsesAgentRange(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	created := e.createSubaccount(t, http.StatusCreated, c, botBody)
	if created.Card == nil || created.Card.Number == nil || !pan.IsAgentCard(*created.Card.Number) || !pan.Valid(*created.Card.Number) {
		t.Fatalf("created card = %+v, want an agent-range number", created.Card)
	}
	var card api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(created.Subaccount, "card"), c.Token, "replace-1", "")), &card); err != nil {
		t.Fatal(err)
	}
	if card.Number == nil || !pan.IsAgentCard(*card.Number) || !pan.Valid(*card.Number) {
		t.Fatalf("replacement card = %+v, want an agent-range number", card)
	}
}

func TestCards_MainCardKeepsMainRange(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	card := e.issueCard(t, c, "card-1")
	if card.Number == nil || pan.IsAgentCard(*card.Number) || !strings.HasPrefix(*card.Number, pan.Prefix) {
		t.Fatalf("card number = %v, want the main range %s", card.Number, pan.Prefix)
	}
}

func TestSubaccountCard_PublishesOnlySubaccountEvents(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	got := e.createSubaccount(t, http.StatusCreated, c, botBody)
	e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(got.Subaccount), c.Token, "", `{"status":"frozen"}`)
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(got.Subaccount), c.Token, "", "")
	for _, r := range e.events(t) {
		if r.Aggregate == "card" || strings.HasPrefix(r.Type, "card.") {
			t.Fatalf("event %s on %s: a sub-account's card must publish only sub-account events", r.Type, r.Aggregate)
		}
	}
	// And a customer card published beside it still gets its own card.created.
	e.issueCard(t, c, "card-1")
	if n := len(e.eventsOfType(t, "card.created")); n != 1 {
		t.Fatalf("%d card.created events, want 1 (the customer's card)", n)
	}
}

func TestSubaccountCard_NotServedByTheCardRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 100)
	got := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Bot","reference":"b"}`)
	path := "/v1/cards/" + got.Card.Id.String()
	e.mustDo(t, http.StatusNotFound, "GET", path, c.Token, "", "")
	e.mustDo(t, http.StatusNotFound, "PATCH", path, c.Token, "", `{"status":"frozen"}`)
	if n := len(e.eventsOfType(t, "card.updated")); n != 0 {
		t.Fatalf("%d card.updated events, want none for a sub-account's card", n)
	}
}

func TestCreateSubaccount_DefaultsWithoutAnAllocation(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	a := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Bot","reference":"b"}`).Subaccount
	if a.PerTxnLimitMinor != 50000 || a.DailyLimitMinor != 200000 || a.ExpiresAt != nil || len(a.AllowedMerchants) != 0 || a.Allocation.Status != api.None {
		t.Fatalf("sub-account = %+v, want default limits, no expiry, any merchant and no allocation", a)
	}
	if e.ledger.PostCount("agent_allocate") != 0 {
		t.Fatal("no allocation was asked for, none must be posted")
	}
}

func TestCreateSubaccount_OpeningAllocationRefused_IsNotAnError(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 1000)
	got := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Bot","reference":"b","opening_allocation_minor":5000}`)
	if got.Subaccount.Status != api.SubaccountStatusActive || got.Subaccount.Allocation.Status != api.Refused || got.Card == nil || got.Card.Number == nil {
		t.Fatalf("reply = %+v, want an active sub-account with a card and a refused allocation", got)
	}
	if e.ledger.PostedBalance(t, c.Code) != 1000 || e.ledger.PostedBalance(t, subCode(c, got.Subaccount)) != 0 {
		t.Fatal("a refused allocation must move nothing")
	}
	if n := len(e.eventsOfType(t, "subaccount.created")); n != 1 {
		t.Fatalf("%d subaccount.created events, want 1", n)
	}
}

func TestCreateSubaccount_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	first := true
	idempotencytest.Duplicate(t, func() (string, error) {
		want := http.StatusOK
		if first {
			want, first = http.StatusCreated, false
		}
		return createSubaccountCall(e, c, botBody, want)
	})
	assertOneSubaccount(t, e, c)
	// The repeat returns the stored state and never a number.
	again := e.createSubaccount(t, http.StatusOK, c, botBody)
	if again.Card == nil || again.Card.Number != nil || again.Subaccount.Status != api.SubaccountStatusActive {
		t.Fatalf("repeat = %+v, want the active sub-account and its card without the number", again)
	}
}

func TestCreateSubaccount_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2) // a flow that needs a second connection inside its transaction deadlocks here
	c := e.funded(t, "alice", 10000)
	var mu sync.Mutex
	created := 0
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		status, body, err := e.do("POST", subaccountsPath(c), c.Token, "", botBody)
		if err != nil || (status != http.StatusCreated && status != http.StatusOK) {
			return "", fmt.Errorf("create sub-account: %d %s %v", status, body, err)
		}
		var got api.SubaccountWithCard
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			return "", err
		}
		if status == http.StatusCreated {
			mu.Lock()
			created++
			mu.Unlock()
			if got.Card == nil || got.Card.Number == nil {
				return "", fmt.Errorf("the creating request got no card number: %s", body)
			}
		} else if got.Card == nil || got.Card.Number != nil {
			return "", fmt.Errorf("a repeat got a card number or no card: %s", body)
		}
		return got.Subaccount.Id.String(), nil
	})
	if created != 1 {
		t.Fatalf("%d requests answered 201, want exactly 1", created)
	}
	assertOneSubaccount(t, e, c)
}

func createSubaccountCall(e *env, c customer, body string, want int) (string, error) {
	status, reply, err := e.do("POST", subaccountsPath(c), c.Token, "", body)
	if err != nil || status != want {
		return "", fmt.Errorf("create sub-account: %d %s %v, want %d", status, reply, err, want)
	}
	var got api.SubaccountWithCard
	if err := json.Unmarshal([]byte(reply), &got); err != nil {
		return "", err
	}
	return got.Subaccount.Id.String(), nil
}

// assertOneSubaccount checks the effects of any number of identical creates: one sub-account, one card, one sub-account, one
// allocation and one subaccount.created.
func assertOneSubaccount(t *testing.T, e *env, c customer) {
	t.Helper()
	if e.count(t, "subaccounts") != 1 || e.count(t, "cards") != 1 || e.ledger.AccountCount() != 2 || e.ledger.PostCount("agent_allocate") != 1 || len(e.eventsOfType(t, "subaccount.created")) != 1 {
		t.Fatalf("%d sub-accounts, %d cards, %d ledger accounts, %d allocations, %d subaccount.created; want 1, 1, 2 (main and sub), 1, 1",
			e.count(t, "subaccounts"), e.count(t, "cards"), e.ledger.AccountCount(), e.ledger.PostCount("agent_allocate"), len(e.eventsOfType(t, "subaccount.created")))
	}
	if e.ledger.PostedBalance(t, c.Code) != 6000 {
		t.Fatalf("main balance %d, want 6000: the allocation must move 4000 once", e.ledger.PostedBalance(t, c.Code))
	}
}

func TestCreateSubaccount_SameReferenceDifferentBody_Conflict(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	e.createSubaccount(t, http.StatusCreated, c, botBody)
	reply := e.mustDo(t, http.StatusConflict, "POST", subaccountsPath(c), c.Token, "", strings.Replace(botBody, "Shopper", "Other", 1))
	if !strings.Contains(reply, "idempotency_conflict") {
		t.Fatalf("reply = %s, want idempotency_conflict", reply)
	}
	// Another account's sub-accounts may reuse the reference.
	bob := e.funded(t, "bob", 10000)
	e.createSubaccount(t, http.StatusCreated, bob, botBody)
}

func TestCreateSubaccount_LedgerUnavailable_RetryFinishesTheSubaccount(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	e.ledger.FailNextPost(codes.Unavailable)
	reply := e.mustDo(t, http.StatusServiceUnavailable, "POST", subaccountsPath(c), c.Token, "", botBody)
	if !strings.Contains(reply, "ledger_unavailable") {
		t.Fatalf("reply = %s, want ledger_unavailable", reply)
	}
	var status string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from subaccounts").Scan(&status); err != nil || status != "pending" {
		t.Fatalf("sub-account status = %q (%v), want the committed pending row", status, err)
	}
	if e.count(t, "cards") != 0 || len(e.eventsOfType(t, "subaccount.created")) != 0 {
		t.Fatal("the failed attempt must leave no card and no event")
	}
	got := e.createSubaccount(t, http.StatusCreated, c, botBody)
	if got.Subaccount.Status != api.SubaccountStatusActive || got.Card == nil || got.Card.Number == nil || got.Subaccount.Allocation.Status != api.Allocated {
		t.Fatalf("retry = %+v, want the finished sub-account with its card number", got)
	}
	assertOneSubaccount(t, e, c)
}

func TestCreateSubaccount_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	past := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for name, tc := range map[string]struct {
		c    customer
		path string
		body string
		want int
	}{
		"empty name":                {alice, "", `{"name":"","reference":"r"}`, http.StatusBadRequest},
		"control character in name": {alice, "", "{\"name\":\"a\\u0007b\",\"reference\":\"r\"}", http.StatusBadRequest},
		"reference with a space":    {alice, "", `{"name":"n","reference":"a b"}`, http.StatusBadRequest},
		"no reference":              {alice, "", `{"name":"n"}`, http.StatusBadRequest},
		"zero limit":                {alice, "", `{"name":"n","reference":"r","per_txn_limit_minor":0}`, http.StatusBadRequest},
		"bad category":              {alice, "", `{"name":"n","reference":"r","blocked_mccs":["12"]}`, http.StatusBadRequest},
		"long merchant ID":          {alice, "", `{"name":"n","reference":"r","allowed_merchants":["0123456789abcdef"]}`, http.StatusBadRequest},
		"blank merchant ID":         {alice, "", `{"name":"n","reference":"r","allowed_merchants":["  "]}`, http.StatusBadRequest},
		"expiry in the past":        {alice, "", `{"name":"n","reference":"r","expires_at":"` + past + `"}`, http.StatusBadRequest},
		"negative allocation":       {alice, "", `{"name":"n","reference":"r","opening_allocation_minor":-1}`, http.StatusBadRequest},
		"unknown field":             {alice, "", `{"name":"n","reference":"r","card":"x"}`, http.StatusBadRequest},
		"another customer's":        {bob, subaccountsPath(alice), `{"name":"n","reference":"r"}`, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = subaccountsPath(tc.c)
			}
			status, body, err := e.do("POST", path, tc.c.Token, "", tc.body)
			if err != nil || status != tc.want {
				t.Fatalf("= %d %s %v, want %d", status, body, err, tc.want)
			}
		})
	}
	if e.count(t, "subaccounts") != 0 {
		t.Fatal("a refused request must leave no sub-account row")
	}
}

func TestSubaccount_OtherCustomersSubaccountIsNotFound(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.funded(t, "alice", 100), e.newCustomer(t, "bob")
	a := e.createSubaccount(t, http.StatusCreated, alice, `{"name":"Bot","reference":"b"}`).Subaccount
	for method, body := range map[string]string{"GET": "", "PATCH": `{"status":"frozen"}`, "DELETE": ""} {
		e.mustDo(t, http.StatusNotFound, method, subaccountPath(a), bob.Token, "", body)
	}
	if n := len(e.eventsOfType(t, "subaccount.updated")); n != 0 {
		t.Fatalf("%d subaccount.updated events, want none: bob's calls changed nothing", n)
	}
	_, foreign, _ := e.do("GET", subaccountPath(a), bob.Token, "", "")
	_, unknown, _ := e.do("GET", "/v1/sub-accounts/00000000-0000-4000-8000-000000000000", bob.Token, "", "")
	if foreign != unknown {
		t.Fatalf("foreign %s differs from unknown %s", foreign, unknown)
	}
}

func TestUpdateSubaccount_RulesAndFreeze_RaiseTheVersionAndPublishSubaccountUpdated(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	exp := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	patch := func(body string) api.Subaccount {
		var got api.Subaccount
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), c.Token, "", body)), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := patch(`{"per_txn_limit_minor":900,"allowed_merchants":["NEWSHOP"],"blocked_mccs":[],"expires_at":"` + exp.Format(time.RFC3339) + `"}`)
	if got.Version != 2 || got.PerTxnLimitMinor != 900 || got.DailyLimitMinor != 5000 || strings.Join(got.AllowedMerchants, ",") != "NEWSHOP" || len(got.BlockedMccs) != 0 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("after rules = %+v", got)
	}
	if got = patch(`{"status":"frozen"}`); got.Version != 3 || got.Status != api.SubaccountStatusFrozen {
		t.Fatalf("after freeze = %+v", got)
	}
	if got = patch(`{"status":"active"}`); got.Version != 4 || got.Status != api.SubaccountStatusActive {
		t.Fatalf("after unfreeze = %+v", got)
	}

	updated := e.eventsOfType(t, "subaccount.updated")
	if len(updated) != 3 {
		t.Fatalf("%d subaccount.updated events, want 3", len(updated))
	}
	var ev eventsv1.SubaccountUpdated
	updated[0].payload(t, &ev)
	if updated[0].Key != c.AccountID.String() || ev.Subaccount.Version != 2 || ev.Subaccount.PerTxnLimitMinor != 900 || ev.Subaccount.ExpiresAt.AsTime().Unix() != exp.Unix() ||
		strings.Join(ev.Subaccount.AllowedMerchants, ",") != "NEWSHOP" || len(ev.Subaccount.CardPanHmac) != 32 || ev.Subaccount.CardExpiry == "" || ev.Subaccount.LedgerAccountId == "" {
		t.Fatalf("first subaccount.updated = key %s %v, want the new rules at version 2 with the card's HMAC and expiry", updated[0].Key, ev.Subaccount)
	}
	updated[1].payload(t, &ev)
	if ev.Subaccount.Version != 3 || ev.Subaccount.Status != "frozen" {
		t.Fatalf("second subaccount.updated = %v", ev.Subaccount)
	}
}

func TestUpdateSubaccount_ExpiresAtAlone_MovesAndPublishes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	exp := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	body := `{"expires_at":"` + exp.Format(time.RFC3339) + `"}`

	var got api.Subaccount
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), c.Token, "", body)), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.PerTxnLimitMinor != 2000 {
		t.Fatalf("after moving expiry = %+v, want version 2, the new expiry and the other rules unchanged", got)
	}
	e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), c.Token, "", body)
	updated := e.eventsOfType(t, "subaccount.updated")
	var ev eventsv1.SubaccountUpdated
	updated[0].payload(t, &ev)
	if len(updated) != 1 || ev.Subaccount.ExpiresAt.AsTime().Unix() != exp.Unix() {
		t.Fatalf("%d subaccount.updated events, want one that carries the new expiry; a repeat of the same value writes none", len(updated))
	}
}

func TestUpdateSubaccount_NoChange_WritesNoEventAndKeepsTheVersion(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), c.Token, "", `{}`)
	e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), c.Token, "", `{"status":"active","per_txn_limit_minor":2000,"allowed_merchants":["ACME","SHOP3"]}`)
	if got := e.getSubaccount(t, c, a); got.Version != 1 || len(e.eventsOfType(t, "subaccount.updated")) != 0 {
		t.Fatalf("version %d, %d events: a patch that changes nothing must write neither", got.Version, len(e.eventsOfType(t, "subaccount.updated")))
	}
}

func TestUpdateSubaccount_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	idempotencytest.Duplicate(t, func() (string, error) {
		return patchSubaccountCall(e, c, a, `{"status":"frozen","daily_limit_minor":1234}`)
	})
	if got := e.getSubaccount(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "subaccount.updated")) != 1 {
		t.Fatalf("version %d, %d events after a repeated patch, want 2 and 1", got.Version, len(e.eventsOfType(t, "subaccount.updated")))
	}
}

func TestUpdateSubaccount_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		return patchSubaccountCall(e, c, a, `{"status":"frozen","daily_limit_minor":1234}`)
	})
	if got := e.getSubaccount(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "subaccount.updated")) != 1 {
		t.Fatalf("version %d, %d events after concurrent identical patches, want 2 and 1", got.Version, len(e.eventsOfType(t, "subaccount.updated")))
	}
}

func patchSubaccountCall(e *env, c customer, a api.Subaccount, body string) (string, error) {
	status, reply, err := e.do("PATCH", subaccountPath(a), c.Token, "", body)
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("patch sub-account: %d %s %v", status, reply, err)
	}
	return reply, nil
}

func TestUpdateSubaccount_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	past := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for name, body := range map[string]string{
		"status closing":   `{"status":"closing"}`,
		"zero limit":       `{"daily_limit_minor":0}`,
		"bad category":     `{"blocked_mccs":["x"]}`,
		"long merchant ID": `{"allowed_merchants":["0123456789abcdef"]}`,
		"expiry in past":   `{"expires_at":"` + past + `"}`,
		"unknown field":    `{"name":"x"}`,
		"not json":         `[`,
	} {
		t.Run(name, func(t *testing.T) {
			e.mustDo(t, http.StatusBadRequest, "PATCH", subaccountPath(a), c.Token, "", body)
		})
	}
	if n := len(e.eventsOfType(t, "subaccount.updated")); n != 0 {
		t.Fatalf("%d subaccount.updated events, want none", n)
	}
}

func TestCloseSubaccount_MarksClosingAndPublishesOnce(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	var got api.Subaccount
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != api.SubaccountStatusClosing || got.Version != 2 {
		t.Fatalf("sub-account = %+v, want closing at version 2", got)
	}
	updated := e.eventsOfType(t, "subaccount.updated")
	var ev eventsv1.SubaccountUpdated
	if len(updated) != 1 {
		t.Fatalf("%d subaccount.updated events, want 1", len(updated))
	}
	updated[0].payload(t, &ev)
	if ev.Subaccount.Status != "closing" || ev.Subaccount.Version != 2 || len(ev.Subaccount.CardPanHmac) != 32 {
		t.Fatalf("event = %v, want closing at version 2 with the card still named", ev.Subaccount)
	}
	// A closing sub-account takes no more changes.
	e.mustDo(t, http.StatusConflict, "PATCH", subaccountPath(a), c.Token, "", `{"status":"active"}`)
}

func TestCloseSubaccount_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	idempotencytest.Duplicate(t, func() (string, error) { return deleteSubaccountCall(e, c, a) })
	if n := len(e.eventsOfType(t, "subaccount.updated")); n != 1 {
		t.Fatalf("a repeated close published %d subaccount.updated events, want 1", n)
	}
}

func TestCloseSubaccount_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	idempotencytest.Concurrent(t, 8, func() (string, error) { return deleteSubaccountCall(e, c, a) })
	if got := e.getSubaccount(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "subaccount.updated")) != 1 {
		t.Fatalf("version %d, %d events after concurrent closes, want 2 and 1", got.Version, len(e.eventsOfType(t, "subaccount.updated")))
	}
}

func deleteSubaccountCall(e *env, c customer, a api.Subaccount) (string, error) {
	status, reply, err := e.do("DELETE", subaccountPath(a), c.Token, "", "")
	if err != nil || status != http.StatusAccepted {
		return "", fmt.Errorf("close sub-account: %d %s %v", status, reply, err)
	}
	return reply, nil
}

func TestCloseSubaccounts_WaitsForHoldsThenReturnsTheBalance(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	e.ledger.Hold(t, subCode(c, a), "L1", 700)
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")

	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 {
		t.Fatalf("CloseSubaccounts with a hold = %d, %v, want 0: held funds cannot be returned", n, err)
	}
	if got := e.getSubaccount(t, c, a); got.Status != api.SubaccountStatusClosing || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("sub-account %s with %d returns, want closing and none", got.Status, e.ledger.PostCount("agent_return"))
	}

	e.ledger.EndHolds(t, subCode(c, a))
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseSubaccounts = %d, %v, want 1", n, err)
	}
	got := e.getSubaccount(t, c, a)
	if got.Status != api.SubaccountStatusClosed || got.Version != 3 || got.Balance.PostedMinor != 0 {
		t.Fatalf("sub-account = %+v, want closed at version 3 with an empty sub-account", got)
	}
	if e.ledger.PostedBalance(t, c.Code) != 10000 || e.ledger.PostCount("agent_return") != 1 {
		t.Fatalf("main %d, %d returns, want 10000 and 1", e.ledger.PostedBalance(t, c.Code), e.ledger.PostCount("agent_return"))
	}
	var cardStatus string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from cards where subaccount_id = $1", a.Id).Scan(&cardStatus); err != nil || cardStatus != "closed" {
		t.Fatalf("card status = %q (%v), want closed", cardStatus, err)
	}
	updated := e.eventsOfType(t, "subaccount.updated")
	var ev eventsv1.SubaccountUpdated
	updated[len(updated)-1].payload(t, &ev)
	if len(updated) != 2 || ev.Subaccount.Status != "closed" || ev.Subaccount.Version != 3 || len(ev.Subaccount.CardPanHmac) != 0 || ev.Subaccount.CardExpiry != "" {
		t.Fatalf("%d subaccount.updated events, last %v; want closed at version 3 with no card", len(updated), ev.Subaccount)
	}
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 {
		t.Fatalf("a second pass = %d, %v, want 0", n, err)
	}
	// A closed sub-account takes no change and a repeated close is the same reply.
	e.mustDo(t, http.StatusConflict, "PATCH", subaccountPath(a), c.Token, "", `{"status":"active"}`)
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	if len(e.eventsOfType(t, "subaccount.updated")) != 2 {
		t.Fatal("closing a closed sub-account published an event")
	}
}

// The first pass is held inside the ledger with the sub-account's row locked; the others must skip the row, not wait for it
// and not repeat its work.
func TestCloseSubaccounts_Concurrent_ReturnsOnceAndPublishesOnce(t *testing.T) {
	e := newEnvWithPool(t, 4)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	entered, release := e.ledger.GateListHolds()
	first := make(chan int)
	go func() {
		n, err := e.srv.CloseSubaccounts(t.Context())
		if err != nil {
			t.Error(err)
		}
		first <- n
	}()
	<-entered
	for range 3 {
		if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 {
			t.Fatalf("a pass beside the held one = %d, %v, want 0 and no error", n, err)
		}
	}
	if e.ledger.PostCount("agent_return") != 0 || len(e.eventsOfType(t, "subaccount.updated")) != 1 {
		t.Fatalf("%d returns, %d subaccount.updated while the first pass was held; want none and 1 (closing)",
			e.ledger.PostCount("agent_return"), len(e.eventsOfType(t, "subaccount.updated")))
	}
	release()
	if n := <-first; n != 1 {
		t.Fatalf("the held pass closed %d sub-accounts, want 1", n)
	}
	if e.ledger.PostCount("agent_return") != 1 || len(e.eventsOfType(t, "subaccount.updated")) != 2 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatalf("%d returns, %d subaccount.updated, main %d; want 1, 2 (closing and closed), 10000",
			e.ledger.PostCount("agent_return"), len(e.eventsOfType(t, "subaccount.updated")), e.ledger.PostedBalance(t, c.Code))
	}
}

// The ledger replays a repeated key whatever the body says, so a return whose accounts-side commit failed must not
// make a later, different balance replay the old posting.
func TestCloseSubaccounts_CreditAfterAFailedPass_IsReturnedToo(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on subaccounts from accounts_app"); err != nil {
		t.Fatal(err)
	}
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 || e.ledger.PostCount("agent_return") != 1 {
		t.Fatalf("failed pass = %d, %v, %d returns; want 0 closed after the return posted", n, err, e.ledger.PostCount("agent_return"))
	}
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on subaccounts to accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.ledger.Fund(t, subCode(c, a), 30) // a refund clearing lands before the next pass

	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseSubaccounts = %d, %v, want 1", n, err)
	}
	if got := e.getSubaccount(t, c, a); got.Status != api.SubaccountStatusClosed || got.Balance.PostedMinor != 0 || e.ledger.PostedBalance(t, c.Code) != 10030 {
		t.Fatalf("sub-account %s, sub %d, main %d; want closed, 0 and 10030", got.Status, got.Balance.PostedMinor, e.ledger.PostedBalance(t, c.Code))
	}
}

// Sub-accounts that cannot close yet must not crowd out the ones behind them.
func TestCloseSubaccounts_StuckSubaccountsDoNotStarveLaterOnes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	const stuck = 101 // one more than a page
	for i := range stuck {
		a := e.createSubaccount(t, http.StatusCreated, c, fmt.Sprintf(`{"name":"Bot","reference":"stuck-%d"}`, i)).Subaccount
		e.ledger.Hold(t, subCode(c, a), fmt.Sprintf("L%d", i), 1)
		e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	}
	ready := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Bot","reference":"ready"}`).Subaccount
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(ready), c.Token, "", "")

	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseSubaccounts = %d, %v, want 1: the ready sub-account sits behind %d stuck ones", n, err, stuck)
	}
	if got := e.getSubaccount(t, c, ready); got.Status != api.SubaccountStatusClosed {
		t.Fatalf("ready sub-account is %s, want closed", got.Status)
	}
}

// A ledger that cannot be read must leave every sub-account closing: no return posted, no error that aborts the pass.
func TestCloseSubaccounts_LedgerDown_StaysClosing(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	first := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	second := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Bot","reference":"bot-2"}`).Subaccount
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(first), c.Token, "", "")
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(second), c.Token, "", "")

	e.ledger.FailReads(codes.Unavailable)
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("CloseSubaccounts with the ledger down = %d, %v, %d returns; want 0, no error and none", n, err, e.ledger.PostCount("agent_return"))
	}
	if e.count(t, "subaccounts where status = 'closing'") != 2 { // the API read needs the ledger too
		t.Fatal("want both sub-accounts still closing")
	}
	e.ledger.FailReads(codes.OK)
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 2 {
		t.Fatalf("CloseSubaccounts after the ledger came back = %d, %v, want 2", n, err)
	}
}

func TestCloseSubaccounts_NegativeBalance_StaysClosing(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount
	e.ledger.Fund(t, subCode(c, a), -4500) // a clearing took the sub-account below zero
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 0 {
		t.Fatalf("CloseSubaccounts = %d, %v, want 0: a sub-account that owes cannot finish closing", n, err)
	}
	if got := e.getSubaccount(t, c, a); got.Status != api.SubaccountStatusClosing || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("sub-account %s, %d returns, want closing and none", got.Status, e.ledger.PostCount("agent_return"))
	}
	e.ledger.Fund(t, subCode(c, a), 500) // the owner topped it up to zero
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseSubaccounts after the top-up = %d, %v, want 1", n, err)
	}
}

// A repeat of a create is a recovery path, so the expiry that was in the future when the sub-account was first accepted must
// not turn it into a 400 once the clock has passed it.
func TestCreateSubaccount_RepeatAfterExpiry_FinishesThePendingSubaccount(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	body := `{"name":"Shopper","reference":"bot-1","expires_at":"2026-12-05T12:05:00Z","opening_allocation_minor":4000}`
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on subaccounts from accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.mustDo(t, http.StatusInternalServerError, "POST", subaccountsPath(c), c.Token, "", body)
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on subaccounts to accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(10 * time.Minute)

	got := e.createSubaccount(t, http.StatusCreated, c, body)
	if got.Subaccount.Status != api.SubaccountStatusActive || got.Subaccount.Allocation.Status != api.Allocated || e.ledger.PostCount("agent_allocate") != 1 {
		t.Fatalf("retry = %+v, %d allocations, want the pending sub-account finished with one allocation", got.Subaccount, e.ledger.PostCount("agent_allocate"))
	}
	e.mustDo(t, http.StatusOK, "POST", subaccountsPath(c), c.Token, "", body)
	e.mustDo(t, http.StatusBadRequest, "POST", subaccountsPath(c), c.Token, "", strings.Replace(body, "bot-1", "bot-2", 1)) // a new sub-account still needs a future expiry
}

// A create that fails after the ledger allocation leaves a pending row with no ledger account recorded, so closing it
// would strand the allocated funds. The owner repeats the create, which finishes the sub-account, and then closes it.
func TestCloseSubaccount_Pending_IsRefusedUntilTheCreateIsFinished(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on subaccounts from accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.mustDo(t, http.StatusInternalServerError, "POST", subaccountsPath(c), c.Token, "", botBody) // activation fails after the allocation posted
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on subaccounts to accounts_app"); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := e.db.Owner.QueryRow(t.Context(), "select id::text from subaccounts where status = 'pending'").Scan(&id); err != nil {
		t.Fatalf("no pending sub-account: %v", err)
	}
	e.mustDo(t, http.StatusConflict, "DELETE", "/v1/sub-accounts/"+id, c.Token, "", "")
	if len(e.eventsOfType(t, "subaccount.updated")) != 0 {
		t.Fatal("refusing the close published an event")
	}

	a := e.createSubaccount(t, http.StatusCreated, c, botBody).Subaccount // the retry finishes it; the allocation replays by key
	if a.Id.String() != id || a.Allocation.Status != api.Allocated || e.ledger.PostCount("agent_allocate") != 1 {
		t.Fatalf("retry = %+v, %d allocations, want sub-account %s finished with one allocation", a, e.ledger.PostCount("agent_allocate"), id)
	}
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	if n, err := e.srv.CloseSubaccounts(t.Context()); err != nil || n != 1 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatalf("CloseSubaccounts = %d, %v, main %d; want 1 and the allocation returned", n, err, e.ledger.PostedBalance(t, c.Code))
	}
}
