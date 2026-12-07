//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

const (
	allocate = `{"amount_minor":1500}`
	smallBot = `{"name":"Bot","reference":"bot-1","opening_allocation_minor":2000}`
)

func movePath(a api.Subaccount, kind string) string {
	return "/v1/sub-accounts/" + a.Id.String() + "/" + kind
}

// botFor is a customer with 10000 on the main account and a sub-account holding 2000.
func (e *env) botFor(t *testing.T, name string) (customer, api.Subaccount) {
	t.Helper()
	c := e.funded(t, name, 10000)
	return c, e.createSubaccount(t, http.StatusCreated, c, smallBot).Subaccount
}

func moveCall(e *env, token, path, key, body string) func() (string, error) {
	return func() (string, error) {
		status, got, err := e.do("POST", path, token, key, body)
		if err != nil || status != http.StatusCreated {
			return "", errStatus(status, got, err)
		}
		return got, nil
	}
}

func TestAllocateToSubaccount_MovesMoneyFromMainToSubAccount(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	var got api.SubaccountMovement
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, "k1", allocate)), &got); err != nil {
		t.Fatal(err)
	}
	if got.SubaccountId != a.Id || got.Kind != api.SubaccountMovementKindAllocation || got.AmountMinor != 1500 || got.TransactionId == uuid.Nil {
		t.Errorf("reply = %+v, want an allocation of 1500 to the sub-account with its ledger transaction", got)
	}
	if main, sub := e.ledger.PostedBalance(t, c.Code), e.ledger.PostedBalance(t, subCode(c, a)); main != 6500 || sub != 3500 {
		t.Errorf("main %d sub %d, want 6500 and 3500", main, sub)
	}
}

func TestAllocateToSubaccount_Duplicate(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Duplicate(t, moveCall(e, c.Token, movePath(a, "allocations"), "k1", allocate))
	if n := e.ledger.PostCount("agent_allocate"); n != 2 { // the opening allocation and this one
		t.Errorf("%d allocations for one key, want 2 (opening and this)", n)
	}
	if sub := e.ledger.PostedBalance(t, subCode(c, a)); sub != 3500 {
		t.Errorf("sub-account %d, want 3500: the allocation must move once", sub)
	}
}

func TestAllocateToSubaccount_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Concurrent(t, 8, moveCall(e, c.Token, movePath(a, "allocations"), "k1", allocate))
	if sub := e.ledger.PostedBalance(t, subCode(c, a)); sub != 3500 || e.ledger.PostCount("agent_allocate") != 2 {
		t.Errorf("sub-account %d with %d allocations, want 3500 and 2", sub, e.ledger.PostCount("agent_allocate"))
	}
}

func TestAllocateToSubaccount_SameKeyOtherAmount_Conflict(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, "k1", allocate)
	e.mustDo(t, http.StatusConflict, "POST", movePath(a, "allocations"), c.Token, "k1", `{"amount_minor":1600}`)
}

// The ledger key of a request must not meet the keys the service itself uses for the opening allocation and the closing.
func TestAllocateToSubaccount_KeyNamedLikeAnInternalKey_IsARealAllocation(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	for _, key := range []string{"open", "close:2000"} {
		e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, key, allocate)
	}
	if sub := e.ledger.PostedBalance(t, subCode(c, a)); sub != 5000 {
		t.Errorf("sub-account %d, want 5000: a request key must not replay the opening allocation", sub)
	}
}

func TestAllocateToSubaccount_TwoClientsWithTheSameKeyAreSeparate(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	t1 := e.clientToken(t, e.createClient(t, c, "c1", clientBody))
	t2 := e.clientToken(t, e.createClient(t, c, "c2", clientBody))
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), t1, "same", allocate)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), t2, "same", `{"amount_minor":700}`)
	if sub := e.ledger.PostedBalance(t, subCode(c, a)); sub != 4200 {
		t.Errorf("sub-account %d, want 4200: two clients' allocations under one key string are two allocations", sub)
	}
}

// The ledger refuses a key over 256 bytes, and the contract accepts request keys up to 255.
func TestMoveMoney_LongestKeyReachesTheLedger(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	key := strings.Repeat("k", 255)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, key, allocate)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "returns"), c.Token, key, `{"amount_minor":500}`)
	if sub := e.ledger.PostedBalance(t, subCode(c, a)); sub != 3000 {
		t.Errorf("sub-account %d, want 3000 after an allocation of 1500 and a return of 500", sub)
	}
}

// The accounts transaction can roll back after the ledger commits. A retry then meets the ledger's first posting for the
// key, and must not report an amount that was never moved.
func TestAllocateToSubaccount_LedgerKeptAnotherAmount_IsAConflict(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, "k1", allocate)
	if _, err := e.db.Owner.Exec(t.Context(), "delete from idempotency_keys where key = 'k1'"); err != nil {
		t.Fatal(err)
	}
	reply := e.mustDo(t, http.StatusConflict, "POST", movePath(a, "allocations"), c.Token, "k1", `{"amount_minor":1600}`)
	if !strings.Contains(reply, `"idempotency_conflict"`) {
		t.Errorf("reply = %s, want idempotency_conflict", reply)
	}
	if e.ledger.PostedBalance(t, subCode(c, a)) != 3500 {
		t.Error("the conflicting retry changed the sub-account")
	}
}

func TestAllocateToSubaccount_RefusedAboveTheMainBalance(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	reply := e.mustDo(t, http.StatusUnprocessableEntity, "POST", movePath(a, "allocations"), c.Token, "k1", `{"amount_minor":8001}`)
	if !strings.Contains(reply, `"reason":"insufficient_funds"`) {
		t.Errorf("reply = %s, want insufficient_funds", reply)
	}
	if e.ledger.PostedBalance(t, subCode(c, a)) != 2000 {
		t.Error("a refused allocation moved money")
	}
	// A refusal is not stored: the same key works once there are funds.
	e.ledger.Fund(t, c.Code, 1)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), c.Token, "k1", `{"amount_minor":8001}`)
}

func TestMoveMoney_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	bob := e.funded(t, "bob", 100)
	for _, kind := range []string{"allocations", "returns"} {
		for name, body := range map[string]string{"zero": `{"amount_minor":0}`, "negative": `{"amount_minor":-5}`, "over DE4": `{"amount_minor":1000000000000}`, "no amount": `{}`, "extra field": `{"amount_minor":5,"x":1}`} {
			if status, got, _ := e.do("POST", movePath(a, kind), c.Token, "k-"+strings.ReplaceAll(name, " ", "-"), body); status != http.StatusBadRequest {
				t.Errorf("%s %s: %d %s, want 400", kind, name, status, got)
			}
		}
		e.mustDo(t, http.StatusBadRequest, "POST", movePath(a, kind), c.Token, "", allocate)
		e.mustDo(t, http.StatusNotFound, "POST", movePath(a, kind), bob.Token, "k1", allocate)
		e.mustDo(t, http.StatusNotFound, "POST", "/v1/sub-accounts/"+uuid.NewString()+"/"+kind, c.Token, "k1", allocate)
	}
	if n := e.ledger.PostCount("agent_allocate") + e.ledger.PostCount("agent_return"); n != 1 {
		t.Errorf("%d postings after refusals, want only the opening allocation", n)
	}
}

func TestMoveMoney_RefusedForAClosingSubaccount(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.ledger.Hold(t, subCode(c, a), "000000000000001", 100) // keeps the closing job from finishing
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	for _, kind := range []string{"allocations", "returns"} {
		reply := e.mustDo(t, http.StatusConflict, "POST", movePath(a, kind), c.Token, "k-"+kind, allocate)
		if !strings.Contains(reply, "invalid_state") {
			t.Errorf("%s: reply = %s, want invalid_state", kind, reply)
		}
	}
}

func TestReturnFromSubaccount_MovesMoneyBackAndNeverHeldFunds(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.ledger.Hold(t, subCode(c, a), "000000000000001", 1500)
	reply := e.mustDo(t, http.StatusUnprocessableEntity, "POST", movePath(a, "returns"), c.Token, "k1", `{"amount_minor":501}`)
	if !strings.Contains(reply, `"reason":"insufficient_funds"`) {
		t.Errorf("reply = %s, want insufficient_funds: held funds cannot be returned", reply)
	}
	var got api.SubaccountMovement
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(a, "returns"), c.Token, "k2", `{"amount_minor":500}`)), &got); err != nil {
		t.Fatal(err)
	}
	if got.Kind != api.SubaccountMovementKindReturn || got.AmountMinor != 500 {
		t.Errorf("reply = %+v, want a return of 500", got)
	}
	if main, sub := e.ledger.PostedBalance(t, c.Code), e.ledger.PostedBalance(t, subCode(c, a)); main != 8500 || sub != 1500 {
		t.Errorf("main %d sub %d, want 8500 and 1500", main, sub)
	}
}

func TestReturnFromSubaccount_Duplicate(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Duplicate(t, moveCall(e, c.Token, movePath(a, "returns"), "k1", `{"amount_minor":500}`))
	if n, sub := e.ledger.PostCount("agent_return"), e.ledger.PostedBalance(t, subCode(c, a)); n != 1 || sub != 1500 {
		t.Errorf("%d returns, sub-account %d, want 1 and 1500", n, sub)
	}
}

func TestReturnFromSubaccount_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Concurrent(t, 8, moveCall(e, c.Token, movePath(a, "returns"), "k1", `{"amount_minor":500}`))
	if n, sub := e.ledger.PostCount("agent_return"), e.ledger.PostedBalance(t, subCode(c, a)); n != 1 || sub != 1500 {
		t.Errorf("%d returns, sub-account %d under 8 concurrent calls, want 1 and 1500", n, sub)
	}
}

func replaceCall(e *env, c customer, a api.Subaccount, key string) func() (string, error) {
	return func() (string, error) {
		status, got, err := e.do("POST", movePath(a, "card"), c.Token, key, "")
		if err != nil || status != http.StatusCreated {
			return "", errStatus(status, got, err)
		}
		var card api.Card
		if err := json.Unmarshal([]byte(got), &card); err != nil {
			return "", err
		}
		return card.Id.String(), nil
	}
}

func TestReplaceSubaccountCard_ClosesTheOldCardAndPublishesTheNewOne(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	old := e.getSubaccountCardID(t, a)
	var card api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(a, "card"), c.Token, "k1", "")), &card); err != nil {
		t.Fatal(err)
	}
	if card.Number == nil || !pan.Valid(*card.Number) || card.Id == old || card.Status != api.CardStatusActive {
		t.Fatalf("card = %+v, want a new active card with its number", card)
	}
	var oldStatus string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from cards where id = $1", old).Scan(&oldStatus); err != nil || oldStatus != "closed" {
		t.Errorf("old card status %q (%v), want closed", oldStatus, err)
	}
	updated := e.eventsOfType(t, "subaccount.updated")
	if len(updated) != 1 {
		t.Fatalf("%d subaccount.updated events, want 1", len(updated))
	}
	var ev eventsv1.SubaccountUpdated
	updated[0].payload(t, &ev)
	if ev.GetSubaccount().GetVersion() != 2 || len(ev.GetSubaccount().GetCardPanHmac()) != 32 || ev.GetSubaccount().GetCardExpiry() != card.Expiry {
		t.Errorf("event sub-account = %+v, want version 2 and the new card's hash and expiry", ev.GetSubaccount())
	}
	if want := pan.Hash(testPANKey, *card.Number); string(ev.GetSubaccount().GetCardPanHmac()) != string(want) {
		t.Error("the event carries a hash that is not the new card's")
	}
	if n := len(e.eventsOfType(t, "card.created")) + len(e.eventsOfType(t, "card.updated")); n != 0 {
		t.Errorf("%d card events, want none: a sub-account's card publishes only sub-account events", n)
	}
	// The reply to a repeat has no number.
	var again api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(a, "card"), c.Token, "k1", "")), &again); err != nil || again.Id != card.Id || again.Number != nil {
		t.Errorf("repeat = %+v (%v), want the same card without the number", again, err)
	}
}

func (e *env) getSubaccountCardID(t *testing.T, a api.Subaccount) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.db.Owner.QueryRow(t.Context(), "select id from cards where subaccount_id = $1 and status <> 'closed'", a.Id).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestReplaceSubaccountCard_Duplicate(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Duplicate(t, replaceCall(e, c, a, "k1"))
	if n := e.count(t, "cards"); n != 2 {
		t.Errorf("%d cards for one key, want 2 (the replaced one and the new one)", n)
	}
}

func TestReplaceSubaccountCard_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c, a := e.botFor(t, "alice")
	idempotencytest.Concurrent(t, 8, replaceCall(e, c, a, "k1"))
	if n, ev := e.count(t, "cards"), len(e.eventsOfType(t, "subaccount.updated")); n != 2 || ev != 1 {
		t.Errorf("%d cards and %d subaccount.updated under 8 concurrent calls, want 2 and 1", n, ev)
	}
}

func TestReplaceSubaccountCard_RefusedForAClosedOrOtherCustomersSubaccount(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	bob := e.funded(t, "bob", 100)
	e.mustDo(t, http.StatusNotFound, "POST", movePath(a, "card"), bob.Token, "k1", "")
	e.mustDo(t, http.StatusBadRequest, "POST", movePath(a, "card"), c.Token, "", "")
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), c.Token, "", "")
	if _, err := e.srv.CloseSubaccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	reply := e.mustDo(t, http.StatusConflict, "POST", movePath(a, "card"), c.Token, "k2", "")
	if !strings.Contains(reply, "invalid_state") {
		t.Errorf("reply = %s, want invalid_state", reply)
	}
}

func TestListSubaccounts_ShowsBalancesNewestFirstWithPaging(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	for i := range 3 {
		e.createSubaccount(t, http.StatusCreated, c, fmt.Sprintf(`{"name":"Bot %d","reference":"bot-%d","opening_allocation_minor":%d}`, i, i, 100*(i+1)))
	}
	list := func(query string) api.SubaccountList {
		var got api.SubaccountList
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", subaccountsPath(c)+query, c.Token, "", "")), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	all := list("")
	if len(all.Subaccounts) != 3 || all.Subaccounts[0].Reference != "bot-2" || all.Subaccounts[0].Balance == nil || all.Subaccounts[0].Balance.PostedMinor != 300 || all.NextCursor != nil {
		t.Fatalf("list = %+v, want three sub-accounts, newest first, with balances", all)
	}
	first := list("?limit=2")
	if len(first.Subaccounts) != 2 || first.NextCursor == nil {
		t.Fatalf("first page = %+v, want two sub-accounts and a cursor", first)
	}
	rest := list("?limit=2&cursor=" + *first.NextCursor)
	if len(rest.Subaccounts) != 1 || rest.Subaccounts[0].Reference != "bot-0" || rest.NextCursor != nil {
		t.Fatalf("second page = %+v, want the oldest sub-account and no cursor", rest)
	}
	for _, q := range []string{"?limit=0", "?limit=101", "?cursor=nope"} {
		e.mustDo(t, http.StatusBadRequest, "GET", subaccountsPath(c)+q, c.Token, "", "")
	}
	bob := e.funded(t, "bob", 100)
	e.mustDo(t, http.StatusNotFound, "GET", subaccountsPath(c), bob.Token, "", "")
}

func TestListSubaccountTransactions_ShowsTheSubAccountOnly(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.ledger.Hold(t, subCode(c, a), "000000000000007", 300)
	e.ledger.Hold(t, c.Code, "000000000000008", 900)
	var page api.ActivityPage
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", subaccountPath(a)+"/transactions", c.Token, "", "")), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Holds) != 1 || page.Holds[0].LifecycleId != "000000000000007" || page.Holds[0].HeldMinor != 300 {
		t.Errorf("holds = %+v, want the sub-account's one hold and not the main account's", page.Holds)
	}
	if len(page.Transactions) != 1 || page.Transactions[0].Type != "subaccount_allocate" || page.Transactions[0].AmountMinor != 2000 {
		t.Errorf("transactions = %+v, want the opening allocation as +2000 on the sub-account", page.Transactions)
	}
	bob := e.funded(t, "bob", 100)
	e.mustDo(t, http.StatusNotFound, "GET", subaccountPath(a)+"/transactions", bob.Token, "", "")
	e.mustDo(t, http.StatusBadRequest, "GET", subaccountPath(a)+"/transactions?limit=0", c.Token, "", "")
}

func TestSubaccountAPI_ClientTokenDrivesTheWholeSubaccountSurface(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	cl := e.createClient(t, c, "c1", clientBody)
	token := e.clientToken(t, cl)
	var created api.SubaccountWithCard
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", subaccountsPath(c), token, "", smallBot)), &created); err != nil {
		t.Fatal(err)
	}
	a := created.Subaccount
	var by *uuid.UUID
	if err := e.db.Owner.QueryRow(t.Context(), "select created_by_client_id from subaccounts where id = $1", a.Id).Scan(&by); err != nil || by == nil || *by != cl.Id {
		t.Fatalf("created_by_client_id = %v (%v), want the client %v", by, err, cl.Id)
	}
	e.mustDo(t, http.StatusOK, "GET", subaccountsPath(c), token, "", "")
	e.mustDo(t, http.StatusOK, "GET", subaccountPath(a), token, "", "")
	e.mustDo(t, http.StatusOK, "GET", subaccountPath(a)+"/transactions", token, "", "")
	e.mustDo(t, http.StatusOK, "PATCH", subaccountPath(a), token, "", `{"status":"frozen"}`)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "allocations"), token, "k1", allocate)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "returns"), token, "k2", `{"amount_minor":100}`)
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "card"), token, "k3", "")
	e.mustDo(t, http.StatusAccepted, "DELETE", subaccountPath(a), token, "", "")
}

func TestCreateSubaccount_ByTheOwner_RecordsNoClient(t *testing.T) {
	e := newEnv(t)
	_, a := e.botFor(t, "alice")
	var by *uuid.UUID
	if err := e.db.Owner.QueryRow(t.Context(), "select created_by_client_id from subaccounts where id = $1", a.Id).Scan(&by); err != nil || by != nil {
		t.Errorf("created_by_client_id = %v (%v), want null for the owner's own request", by, err)
	}
}
