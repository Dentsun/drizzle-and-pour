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

func agentsPath(c customer) string { return "/v1/accounts/" + c.AccountID.String() + "/agents" }

func agentPath(a api.Agent) string { return "/v1/agents/" + a.Id.String() }

func subCode(c customer, a api.Agent) string { return c.Code + ":agent:" + a.Id.String() }

// funded is a customer with posted funds on the main account.
func (e *env) funded(t *testing.T, name string, minor int64) customer {
	t.Helper()
	c := e.newCustomer(t, name)
	e.ledger.Fund(t, c.Code, minor)
	return c
}

func decodeAgent(t *testing.T, body string) api.AgentWithCard {
	t.Helper()
	var got api.AgentWithCard
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return got
}

// createAgent creates an agent and returns the reply.
func (e *env) createAgent(t *testing.T, want int, c customer, body string) api.AgentWithCard {
	t.Helper()
	return decodeAgent(t, e.mustDo(t, want, "POST", agentsPath(c), c.Token, "", body))
}

func (e *env) getAgent(t *testing.T, c customer, a api.Agent) api.Agent {
	t.Helper()
	var got api.Agent
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", agentPath(a), c.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

const botBody = `{"name":"Shopper","external_ref":"bot-1","per_txn_limit_minor":2000,"daily_limit_minor":5000,"blocked_mccs":["7995"],"allowed_merchants":["SHOP3","ACME "],"opening_allocation_minor":4000}`

func TestCreateAgent_CreatesSubAccountCardAndPublishesAgentCreated(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	got := e.createAgent(t, http.StatusCreated, c, botBody)
	a, card := got.Agent, got.Card

	if a.Status != api.AgentStatusActive || a.Version != 1 || a.AccountId != c.AccountID || a.Allocation.Status != api.Allocated || a.Allocation.RequestedMinor != 4000 {
		t.Fatalf("agent = %+v", a)
	}
	if strings.Join(a.AllowedMerchants, ",") != "ACME,SHOP3" || a.PerTxnLimitMinor != 2000 || a.DailyLimitMinor != 5000 {
		t.Fatalf("agent rules = %+v, want trimmed, sorted merchants and the given limits", a)
	}
	if card == nil || card.Number == nil || !pan.Valid(*card.Number) {
		t.Fatalf("card = %+v, want a card with its number", card)
	}
	if e.ledger.PostedBalance(t, c.Code) != 6000 || e.ledger.PostedBalance(t, subCode(c, a)) != 4000 {
		t.Fatalf("balances main %d sub %d, want 6000 and 4000", e.ledger.PostedBalance(t, c.Code), e.ledger.PostedBalance(t, subCode(c, a)))
	}
	if bal := e.getAgent(t, c, a).Balance; bal == nil || bal.PostedMinor != 4000 || bal.AvailableMinor != 4000 {
		t.Fatalf("GET agent balance = %+v, want 4000", bal)
	}

	created := e.eventsOfType(t, "agent.created")
	if len(created) != 1 || created[0].Aggregate != "agent" || created[0].Key != c.AccountID.String() {
		t.Fatalf("agent.created events = %+v, want one keyed by the account ID on the agent aggregate", created)
	}
	var ev eventsv1.AgentCreated
	created[0].payload(t, &ev)
	st := ev.Agent
	var subID string
	if err := e.db.Owner.QueryRow(t.Context(), "select ledger_account_id::text from agents where id = $1", a.Id).Scan(&subID); err != nil {
		t.Fatal(err)
	}
	if st.AgentId != a.Id.String() || st.AccountId != c.AccountID.String() || st.LedgerAccountId != subID || st.Status != "active" || st.Version != 1 ||
		st.PerTxnLimitMinor != 2000 || st.DailyLimitMinor != 5000 || strings.Join(st.AllowedMerchants, ",") != "ACME,SHOP3" || strings.Join(st.BlockedMccs, ",") != "7995" ||
		!bytes.Equal(st.CardPanHmac, pan.Hash(testPANKey, *card.Number)) || st.CardExpiry != card.Expiry {
		t.Fatalf("agent event = %v, want the ID, status, rules, version, sub-account, card HMAC and expiry", st)
	}
}

func TestAgentCard_PublishesOnlyAgentEvents(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	got := e.createAgent(t, http.StatusCreated, c, botBody)
	e.mustDo(t, http.StatusOK, "PATCH", agentPath(got.Agent), c.Token, "", `{"status":"frozen"}`)
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(got.Agent), c.Token, "", "")
	for _, r := range e.events(t) {
		if r.Aggregate == "card" || strings.HasPrefix(r.Type, "card.") {
			t.Fatalf("event %s on %s: an agent's card must publish only agent events", r.Type, r.Aggregate)
		}
	}
	// And a customer card published beside it still gets its own card.created.
	e.issueCard(t, c, "card-1")
	if n := len(e.eventsOfType(t, "card.created")); n != 1 {
		t.Fatalf("%d card.created events, want 1 (the customer's card)", n)
	}
}

func TestAgentCard_NotServedByTheCardRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 100)
	got := e.createAgent(t, http.StatusCreated, c, `{"name":"Bot","external_ref":"b"}`)
	path := "/v1/cards/" + got.Card.Id.String()
	e.mustDo(t, http.StatusNotFound, "GET", path, c.Token, "", "")
	e.mustDo(t, http.StatusNotFound, "PATCH", path, c.Token, "", `{"status":"frozen"}`)
	if n := len(e.eventsOfType(t, "card.updated")); n != 0 {
		t.Fatalf("%d card.updated events, want none for an agent's card", n)
	}
}

func TestCreateAgent_DefaultsWithoutAnAllocation(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	a := e.createAgent(t, http.StatusCreated, c, `{"name":"Bot","external_ref":"b"}`).Agent
	if a.PerTxnLimitMinor != 50000 || a.DailyLimitMinor != 200000 || a.ExpiresAt != nil || len(a.AllowedMerchants) != 0 || a.Allocation.Status != api.None {
		t.Fatalf("agent = %+v, want default limits, no expiry, any merchant and no allocation", a)
	}
	if e.ledger.PostCount("agent_allocate") != 0 {
		t.Fatal("no allocation was asked for, none must be posted")
	}
}

func TestCreateAgent_OpeningAllocationRefused_IsNotAnError(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 1000)
	got := e.createAgent(t, http.StatusCreated, c, `{"name":"Bot","external_ref":"b","opening_allocation_minor":5000}`)
	if got.Agent.Status != api.AgentStatusActive || got.Agent.Allocation.Status != api.Refused || got.Card == nil || got.Card.Number == nil {
		t.Fatalf("reply = %+v, want an active agent with a card and a refused allocation", got)
	}
	if e.ledger.PostedBalance(t, c.Code) != 1000 || e.ledger.PostedBalance(t, subCode(c, got.Agent)) != 0 {
		t.Fatal("a refused allocation must move nothing")
	}
	if n := len(e.eventsOfType(t, "agent.created")); n != 1 {
		t.Fatalf("%d agent.created events, want 1", n)
	}
}

func TestCreateAgent_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	first := true
	idempotencytest.Duplicate(t, func() (string, error) {
		want := http.StatusOK
		if first {
			want, first = http.StatusCreated, false
		}
		return createAgentCall(e, c, botBody, want)
	})
	assertOneAgent(t, e, c)
	// The repeat returns the stored state and never a number.
	again := e.createAgent(t, http.StatusOK, c, botBody)
	if again.Card == nil || again.Card.Number != nil || again.Agent.Status != api.AgentStatusActive {
		t.Fatalf("repeat = %+v, want the active agent and its card without the number", again)
	}
}

func TestCreateAgent_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2) // a flow that needs a second connection inside its transaction deadlocks here
	c := e.funded(t, "alice", 10000)
	var mu sync.Mutex
	created := 0
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		status, body, err := e.do("POST", agentsPath(c), c.Token, "", botBody)
		if err != nil || (status != http.StatusCreated && status != http.StatusOK) {
			return "", fmt.Errorf("create agent: %d %s %v", status, body, err)
		}
		var got api.AgentWithCard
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
		return got.Agent.Id.String(), nil
	})
	if created != 1 {
		t.Fatalf("%d requests answered 201, want exactly 1", created)
	}
	assertOneAgent(t, e, c)
}

func createAgentCall(e *env, c customer, body string, want int) (string, error) {
	status, reply, err := e.do("POST", agentsPath(c), c.Token, "", body)
	if err != nil || status != want {
		return "", fmt.Errorf("create agent: %d %s %v, want %d", status, reply, err, want)
	}
	var got api.AgentWithCard
	if err := json.Unmarshal([]byte(reply), &got); err != nil {
		return "", err
	}
	return got.Agent.Id.String(), nil
}

// assertOneAgent checks the effects of any number of identical creates: one agent, one card, one sub-account, one
// allocation and one agent.created.
func assertOneAgent(t *testing.T, e *env, c customer) {
	t.Helper()
	if e.count(t, "agents") != 1 || e.count(t, "cards") != 1 || e.ledger.AccountCount() != 2 || e.ledger.PostCount("agent_allocate") != 1 || len(e.eventsOfType(t, "agent.created")) != 1 {
		t.Fatalf("%d agents, %d cards, %d ledger accounts, %d allocations, %d agent.created; want 1, 1, 2 (main and sub), 1, 1",
			e.count(t, "agents"), e.count(t, "cards"), e.ledger.AccountCount(), e.ledger.PostCount("agent_allocate"), len(e.eventsOfType(t, "agent.created")))
	}
	if e.ledger.PostedBalance(t, c.Code) != 6000 {
		t.Fatalf("main balance %d, want 6000: the allocation must move 4000 once", e.ledger.PostedBalance(t, c.Code))
	}
}

func TestCreateAgent_SameExternalRefDifferentBody_Conflict(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	e.createAgent(t, http.StatusCreated, c, botBody)
	reply := e.mustDo(t, http.StatusConflict, "POST", agentsPath(c), c.Token, "", strings.Replace(botBody, "Shopper", "Other", 1))
	if !strings.Contains(reply, "idempotency_conflict") {
		t.Fatalf("reply = %s, want idempotency_conflict", reply)
	}
	// Another account's agents may reuse the reference.
	bob := e.funded(t, "bob", 10000)
	e.createAgent(t, http.StatusCreated, bob, botBody)
}

func TestCreateAgent_LedgerUnavailable_RetryFinishesTheAgent(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	e.ledger.FailNextPost(codes.Unavailable)
	reply := e.mustDo(t, http.StatusServiceUnavailable, "POST", agentsPath(c), c.Token, "", botBody)
	if !strings.Contains(reply, "ledger_unavailable") {
		t.Fatalf("reply = %s, want ledger_unavailable", reply)
	}
	var status string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from agents").Scan(&status); err != nil || status != "pending" {
		t.Fatalf("agent status = %q (%v), want the committed pending row", status, err)
	}
	if e.count(t, "cards") != 0 || len(e.eventsOfType(t, "agent.created")) != 0 {
		t.Fatal("the failed attempt must leave no card and no event")
	}
	got := e.createAgent(t, http.StatusCreated, c, botBody)
	if got.Agent.Status != api.AgentStatusActive || got.Card == nil || got.Card.Number == nil || got.Agent.Allocation.Status != api.Allocated {
		t.Fatalf("retry = %+v, want the finished agent with its card number", got)
	}
	assertOneAgent(t, e, c)
}

func TestCreateAgent_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	past := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for name, tc := range map[string]struct {
		c    customer
		path string
		body string
		want int
	}{
		"empty name":                {alice, "", `{"name":"","external_ref":"r"}`, http.StatusBadRequest},
		"control character in name": {alice, "", "{\"name\":\"a\\u0007b\",\"external_ref\":\"r\"}", http.StatusBadRequest},
		"reference with a space":    {alice, "", `{"name":"n","external_ref":"a b"}`, http.StatusBadRequest},
		"no reference":              {alice, "", `{"name":"n"}`, http.StatusBadRequest},
		"zero limit":                {alice, "", `{"name":"n","external_ref":"r","per_txn_limit_minor":0}`, http.StatusBadRequest},
		"bad category":              {alice, "", `{"name":"n","external_ref":"r","blocked_mccs":["12"]}`, http.StatusBadRequest},
		"long merchant ID":          {alice, "", `{"name":"n","external_ref":"r","allowed_merchants":["0123456789abcdef"]}`, http.StatusBadRequest},
		"blank merchant ID":         {alice, "", `{"name":"n","external_ref":"r","allowed_merchants":["  "]}`, http.StatusBadRequest},
		"expiry in the past":        {alice, "", `{"name":"n","external_ref":"r","expires_at":"` + past + `"}`, http.StatusBadRequest},
		"negative allocation":       {alice, "", `{"name":"n","external_ref":"r","opening_allocation_minor":-1}`, http.StatusBadRequest},
		"unknown field":             {alice, "", `{"name":"n","external_ref":"r","card":"x"}`, http.StatusBadRequest},
		"another customer's":        {bob, agentsPath(alice), `{"name":"n","external_ref":"r"}`, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = agentsPath(tc.c)
			}
			status, body, err := e.do("POST", path, tc.c.Token, "", tc.body)
			if err != nil || status != tc.want {
				t.Fatalf("= %d %s %v, want %d", status, body, err, tc.want)
			}
		})
	}
	if e.count(t, "agents") != 0 {
		t.Fatal("a refused request must leave no agent row")
	}
}

func TestAgent_OtherCustomersAgentIsNotFound(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.funded(t, "alice", 100), e.newCustomer(t, "bob")
	a := e.createAgent(t, http.StatusCreated, alice, `{"name":"Bot","external_ref":"b"}`).Agent
	for method, body := range map[string]string{"GET": "", "PATCH": `{"status":"frozen"}`, "DELETE": ""} {
		e.mustDo(t, http.StatusNotFound, method, agentPath(a), bob.Token, "", body)
	}
	if n := len(e.eventsOfType(t, "agent.updated")); n != 0 {
		t.Fatalf("%d agent.updated events, want none: bob's calls changed nothing", n)
	}
	_, foreign, _ := e.do("GET", agentPath(a), bob.Token, "", "")
	_, unknown, _ := e.do("GET", "/v1/agents/00000000-0000-4000-8000-000000000000", bob.Token, "", "")
	if foreign != unknown {
		t.Fatalf("foreign %s differs from unknown %s", foreign, unknown)
	}
}

func TestUpdateAgent_RulesAndFreeze_RaiseTheVersionAndPublishAgentUpdated(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	exp := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	patch := func(body string) api.Agent {
		var got api.Agent
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", agentPath(a), c.Token, "", body)), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := patch(`{"per_txn_limit_minor":900,"allowed_merchants":["NEWSHOP"],"blocked_mccs":[],"expires_at":"` + exp.Format(time.RFC3339) + `"}`)
	if got.Version != 2 || got.PerTxnLimitMinor != 900 || got.DailyLimitMinor != 5000 || strings.Join(got.AllowedMerchants, ",") != "NEWSHOP" || len(got.BlockedMccs) != 0 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("after rules = %+v", got)
	}
	if got = patch(`{"status":"frozen"}`); got.Version != 3 || got.Status != api.AgentStatusFrozen {
		t.Fatalf("after freeze = %+v", got)
	}
	if got = patch(`{"status":"active"}`); got.Version != 4 || got.Status != api.AgentStatusActive {
		t.Fatalf("after unfreeze = %+v", got)
	}

	updated := e.eventsOfType(t, "agent.updated")
	if len(updated) != 3 {
		t.Fatalf("%d agent.updated events, want 3", len(updated))
	}
	var ev eventsv1.AgentUpdated
	updated[0].payload(t, &ev)
	if updated[0].Key != c.AccountID.String() || ev.Agent.Version != 2 || ev.Agent.PerTxnLimitMinor != 900 || ev.Agent.ExpiresAt.AsTime().Unix() != exp.Unix() ||
		strings.Join(ev.Agent.AllowedMerchants, ",") != "NEWSHOP" || len(ev.Agent.CardPanHmac) != 32 || ev.Agent.CardExpiry == "" || ev.Agent.LedgerAccountId == "" {
		t.Fatalf("first agent.updated = key %s %v, want the new rules at version 2 with the card's HMAC and expiry", updated[0].Key, ev.Agent)
	}
	updated[1].payload(t, &ev)
	if ev.Agent.Version != 3 || ev.Agent.Status != "frozen" {
		t.Fatalf("second agent.updated = %v", ev.Agent)
	}
}

func TestUpdateAgent_ExpiresAtAlone_MovesAndPublishes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	exp := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	body := `{"expires_at":"` + exp.Format(time.RFC3339) + `"}`

	var got api.Agent
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", agentPath(a), c.Token, "", body)), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.PerTxnLimitMinor != 2000 {
		t.Fatalf("after moving expiry = %+v, want version 2, the new expiry and the other rules unchanged", got)
	}
	e.mustDo(t, http.StatusOK, "PATCH", agentPath(a), c.Token, "", body)
	updated := e.eventsOfType(t, "agent.updated")
	var ev eventsv1.AgentUpdated
	updated[0].payload(t, &ev)
	if len(updated) != 1 || ev.Agent.ExpiresAt.AsTime().Unix() != exp.Unix() {
		t.Fatalf("%d agent.updated events, want one that carries the new expiry; a repeat of the same value writes none", len(updated))
	}
}

func TestUpdateAgent_NoChange_WritesNoEventAndKeepsTheVersion(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	e.mustDo(t, http.StatusOK, "PATCH", agentPath(a), c.Token, "", `{}`)
	e.mustDo(t, http.StatusOK, "PATCH", agentPath(a), c.Token, "", `{"status":"active","per_txn_limit_minor":2000,"allowed_merchants":["ACME","SHOP3"]}`)
	if got := e.getAgent(t, c, a); got.Version != 1 || len(e.eventsOfType(t, "agent.updated")) != 0 {
		t.Fatalf("version %d, %d events: a patch that changes nothing must write neither", got.Version, len(e.eventsOfType(t, "agent.updated")))
	}
}

func TestUpdateAgent_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	idempotencytest.Duplicate(t, func() (string, error) { return patchAgentCall(e, c, a, `{"status":"frozen","daily_limit_minor":1234}`) })
	if got := e.getAgent(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "agent.updated")) != 1 {
		t.Fatalf("version %d, %d events after a repeated patch, want 2 and 1", got.Version, len(e.eventsOfType(t, "agent.updated")))
	}
}

func TestUpdateAgent_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	idempotencytest.Concurrent(t, 8, func() (string, error) { return patchAgentCall(e, c, a, `{"status":"frozen","daily_limit_minor":1234}`) })
	if got := e.getAgent(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "agent.updated")) != 1 {
		t.Fatalf("version %d, %d events after concurrent identical patches, want 2 and 1", got.Version, len(e.eventsOfType(t, "agent.updated")))
	}
}

func patchAgentCall(e *env, c customer, a api.Agent, body string) (string, error) {
	status, reply, err := e.do("PATCH", agentPath(a), c.Token, "", body)
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("patch agent: %d %s %v", status, reply, err)
	}
	return reply, nil
}

func TestUpdateAgent_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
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
			e.mustDo(t, http.StatusBadRequest, "PATCH", agentPath(a), c.Token, "", body)
		})
	}
	if n := len(e.eventsOfType(t, "agent.updated")); n != 0 {
		t.Fatalf("%d agent.updated events, want none", n)
	}
}

func TestCloseAgent_MarksClosingAndPublishesOnce(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	var got api.Agent
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != api.AgentStatusClosing || got.Version != 2 {
		t.Fatalf("agent = %+v, want closing at version 2", got)
	}
	updated := e.eventsOfType(t, "agent.updated")
	var ev eventsv1.AgentUpdated
	if len(updated) != 1 {
		t.Fatalf("%d agent.updated events, want 1", len(updated))
	}
	updated[0].payload(t, &ev)
	if ev.Agent.Status != "closing" || ev.Agent.Version != 2 || len(ev.Agent.CardPanHmac) != 32 {
		t.Fatalf("event = %v, want closing at version 2 with the card still named", ev.Agent)
	}
	// A closing agent takes no more changes.
	e.mustDo(t, http.StatusConflict, "PATCH", agentPath(a), c.Token, "", `{"status":"active"}`)
}

func TestCloseAgent_Duplicate(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	idempotencytest.Duplicate(t, func() (string, error) { return deleteAgentCall(e, c, a) })
	if n := len(e.eventsOfType(t, "agent.updated")); n != 1 {
		t.Fatalf("a repeated close published %d agent.updated events, want 1", n)
	}
}

func TestCloseAgent_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	idempotencytest.Concurrent(t, 8, func() (string, error) { return deleteAgentCall(e, c, a) })
	if got := e.getAgent(t, c, a); got.Version != 2 || len(e.eventsOfType(t, "agent.updated")) != 1 {
		t.Fatalf("version %d, %d events after concurrent closes, want 2 and 1", got.Version, len(e.eventsOfType(t, "agent.updated")))
	}
}

func deleteAgentCall(e *env, c customer, a api.Agent) (string, error) {
	status, reply, err := e.do("DELETE", agentPath(a), c.Token, "", "")
	if err != nil || status != http.StatusAccepted {
		return "", fmt.Errorf("close agent: %d %s %v", status, reply, err)
	}
	return reply, nil
}

func TestCloseAgents_WaitsForHoldsThenReturnsTheBalance(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	e.ledger.Hold(t, subCode(c, a), "L1", 700)
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")

	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 {
		t.Fatalf("CloseAgents with a hold = %d, %v, want 0: held funds cannot be returned", n, err)
	}
	if got := e.getAgent(t, c, a); got.Status != api.AgentStatusClosing || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("agent %s with %d returns, want closing and none", got.Status, e.ledger.PostCount("agent_return"))
	}

	e.ledger.EndHolds(t, subCode(c, a))
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseAgents = %d, %v, want 1", n, err)
	}
	got := e.getAgent(t, c, a)
	if got.Status != api.AgentStatusClosed || got.Version != 3 || got.Balance.PostedMinor != 0 {
		t.Fatalf("agent = %+v, want closed at version 3 with an empty sub-account", got)
	}
	if e.ledger.PostedBalance(t, c.Code) != 10000 || e.ledger.PostCount("agent_return") != 1 {
		t.Fatalf("main %d, %d returns, want 10000 and 1", e.ledger.PostedBalance(t, c.Code), e.ledger.PostCount("agent_return"))
	}
	var cardStatus string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from cards where agent_id = $1", a.Id).Scan(&cardStatus); err != nil || cardStatus != "closed" {
		t.Fatalf("card status = %q (%v), want closed", cardStatus, err)
	}
	updated := e.eventsOfType(t, "agent.updated")
	var ev eventsv1.AgentUpdated
	updated[len(updated)-1].payload(t, &ev)
	if len(updated) != 2 || ev.Agent.Status != "closed" || ev.Agent.Version != 3 || len(ev.Agent.CardPanHmac) != 0 || ev.Agent.CardExpiry != "" {
		t.Fatalf("%d agent.updated events, last %v; want closed at version 3 with no card", len(updated), ev.Agent)
	}
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 {
		t.Fatalf("a second pass = %d, %v, want 0", n, err)
	}
	// A closed agent takes no change and a repeated close is the same reply.
	e.mustDo(t, http.StatusConflict, "PATCH", agentPath(a), c.Token, "", `{"status":"active"}`)
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	if len(e.eventsOfType(t, "agent.updated")) != 2 {
		t.Fatal("closing a closed agent published an event")
	}
}

// The first pass is held inside the ledger with the agent's row locked; the others must skip the row, not wait for it
// and not repeat its work.
func TestCloseAgents_Concurrent_ReturnsOnceAndPublishesOnce(t *testing.T) {
	e := newEnvWithPool(t, 4)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	entered, release := e.ledger.GateListHolds()
	first := make(chan int)
	go func() {
		n, err := e.srv.CloseAgents(t.Context())
		if err != nil {
			t.Error(err)
		}
		first <- n
	}()
	<-entered
	for range 3 {
		if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 {
			t.Fatalf("a pass beside the held one = %d, %v, want 0 and no error", n, err)
		}
	}
	if e.ledger.PostCount("agent_return") != 0 || len(e.eventsOfType(t, "agent.updated")) != 1 {
		t.Fatalf("%d returns, %d agent.updated while the first pass was held; want none and 1 (closing)",
			e.ledger.PostCount("agent_return"), len(e.eventsOfType(t, "agent.updated")))
	}
	release()
	if n := <-first; n != 1 {
		t.Fatalf("the held pass closed %d agents, want 1", n)
	}
	if e.ledger.PostCount("agent_return") != 1 || len(e.eventsOfType(t, "agent.updated")) != 2 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatalf("%d returns, %d agent.updated, main %d; want 1, 2 (closing and closed), 10000",
			e.ledger.PostCount("agent_return"), len(e.eventsOfType(t, "agent.updated")), e.ledger.PostedBalance(t, c.Code))
	}
}

// The ledger replays a repeated key whatever the body says, so a return whose accounts-side commit failed must not
// make a later, different balance replay the old posting.
func TestCloseAgents_CreditAfterAFailedPass_IsReturnedToo(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on agents from accounts_app"); err != nil {
		t.Fatal(err)
	}
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 || e.ledger.PostCount("agent_return") != 1 {
		t.Fatalf("failed pass = %d, %v, %d returns; want 0 closed after the return posted", n, err, e.ledger.PostCount("agent_return"))
	}
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on agents to accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.ledger.Fund(t, subCode(c, a), 30) // a refund clearing lands before the next pass

	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseAgents = %d, %v, want 1", n, err)
	}
	if got := e.getAgent(t, c, a); got.Status != api.AgentStatusClosed || got.Balance.PostedMinor != 0 || e.ledger.PostedBalance(t, c.Code) != 10030 {
		t.Fatalf("agent %s, sub %d, main %d; want closed, 0 and 10030", got.Status, got.Balance.PostedMinor, e.ledger.PostedBalance(t, c.Code))
	}
}

// Agents that cannot close yet must not crowd out the ones behind them.
func TestCloseAgents_StuckAgentsDoNotStarveLaterOnes(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	const stuck = 101 // one more than a page
	for i := range stuck {
		a := e.createAgent(t, http.StatusCreated, c, fmt.Sprintf(`{"name":"Bot","external_ref":"stuck-%d"}`, i)).Agent
		e.ledger.Hold(t, subCode(c, a), fmt.Sprintf("L%d", i), 1)
		e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	}
	ready := e.createAgent(t, http.StatusCreated, c, `{"name":"Bot","external_ref":"ready"}`).Agent
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(ready), c.Token, "", "")

	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseAgents = %d, %v, want 1: the ready agent sits behind %d stuck ones", n, err, stuck)
	}
	if got := e.getAgent(t, c, ready); got.Status != api.AgentStatusClosed {
		t.Fatalf("ready agent is %s, want closed", got.Status)
	}
}

// A ledger that cannot be read must leave every agent closing: no return posted, no error that aborts the pass.
func TestCloseAgents_LedgerDown_StaysClosing(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	first := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	second := e.createAgent(t, http.StatusCreated, c, `{"name":"Bot","external_ref":"bot-2"}`).Agent
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(first), c.Token, "", "")
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(second), c.Token, "", "")

	e.ledger.FailReads(codes.Unavailable)
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("CloseAgents with the ledger down = %d, %v, %d returns; want 0, no error and none", n, err, e.ledger.PostCount("agent_return"))
	}
	if e.count(t, "agents where status = 'closing'") != 2 { // the API read needs the ledger too
		t.Fatal("want both agents still closing")
	}
	e.ledger.FailReads(codes.OK)
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 2 {
		t.Fatalf("CloseAgents after the ledger came back = %d, %v, want 2", n, err)
	}
}

func TestCloseAgents_NegativeBalance_StaysClosing(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent
	e.ledger.Fund(t, subCode(c, a), -4500) // a clearing took the sub-account below zero
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 0 {
		t.Fatalf("CloseAgents = %d, %v, want 0: an agent that owes cannot finish closing", n, err)
	}
	if got := e.getAgent(t, c, a); got.Status != api.AgentStatusClosing || e.ledger.PostCount("agent_return") != 0 {
		t.Fatalf("agent %s, %d returns, want closing and none", got.Status, e.ledger.PostCount("agent_return"))
	}
	e.ledger.Fund(t, subCode(c, a), 500) // the owner topped it up to zero
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 1 {
		t.Fatalf("CloseAgents after the top-up = %d, %v, want 1", n, err)
	}
}

// A repeat of a create is a recovery path, so the expiry that was in the future when the agent was first accepted must
// not turn it into a 400 once the clock has passed it.
func TestCreateAgent_RepeatAfterExpiry_FinishesThePendingAgent(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	body := `{"name":"Shopper","external_ref":"bot-1","expires_at":"2026-12-05T12:05:00Z","opening_allocation_minor":4000}`
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on agents from accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.mustDo(t, http.StatusInternalServerError, "POST", agentsPath(c), c.Token, "", body)
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on agents to accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(10 * time.Minute)

	got := e.createAgent(t, http.StatusCreated, c, body)
	if got.Agent.Status != api.AgentStatusActive || got.Agent.Allocation.Status != api.Allocated || e.ledger.PostCount("agent_allocate") != 1 {
		t.Fatalf("retry = %+v, %d allocations, want the pending agent finished with one allocation", got.Agent, e.ledger.PostCount("agent_allocate"))
	}
	e.mustDo(t, http.StatusOK, "POST", agentsPath(c), c.Token, "", body)
	e.mustDo(t, http.StatusBadRequest, "POST", agentsPath(c), c.Token, "", strings.Replace(body, "bot-1", "bot-2", 1)) // a new agent still needs a future expiry
}

// A create that fails after the ledger allocation leaves a pending row with no ledger account recorded, so closing it
// would strand the allocated funds. The owner repeats the create, which finishes the agent, and then closes it.
func TestCloseAgent_Pending_IsRefusedUntilTheCreateIsFinished(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "alice", 10000)
	if _, err := e.db.Owner.Exec(t.Context(), "revoke update (status) on agents from accounts_app"); err != nil {
		t.Fatal(err)
	}
	e.mustDo(t, http.StatusInternalServerError, "POST", agentsPath(c), c.Token, "", botBody) // activation fails after the allocation posted
	if _, err := e.db.Owner.Exec(t.Context(), "grant update (status) on agents to accounts_app"); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := e.db.Owner.QueryRow(t.Context(), "select id::text from agents where status = 'pending'").Scan(&id); err != nil {
		t.Fatalf("no pending agent: %v", err)
	}
	e.mustDo(t, http.StatusConflict, "DELETE", "/v1/agents/"+id, c.Token, "", "")
	if len(e.eventsOfType(t, "agent.updated")) != 0 {
		t.Fatal("refusing the close published an event")
	}

	a := e.createAgent(t, http.StatusCreated, c, botBody).Agent // the retry finishes it; the allocation replays by key
	if a.Id.String() != id || a.Allocation.Status != api.Allocated || e.ledger.PostCount("agent_allocate") != 1 {
		t.Fatalf("retry = %+v, %d allocations, want agent %s finished with one allocation", a, e.ledger.PostCount("agent_allocate"), id)
	}
	e.mustDo(t, http.StatusAccepted, "DELETE", agentPath(a), c.Token, "", "")
	if n, err := e.srv.CloseAgents(t.Context()); err != nil || n != 1 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatalf("CloseAgents = %d, %v, main %d; want 1 and the allocation returned", n, err, e.ledger.PostedBalance(t, c.Code))
	}
}
