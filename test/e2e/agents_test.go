//go:build e2e

package e2e

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	grocer = "SIMGROCER000001" // MCC 5411
	shop3  = "SHOP30000000001" // MCC 5651, the outside merchant of the acquirer API
)

// agentWithFunds signs a customer up, funds the account, and lets an API client create an agent holding allocated.
func agentWithFunds(t *testing.T, allocated int64, body map[string]any) (harness.Customer, harness.APIClient, harness.AgentWithCard) {
	t.Helper()
	cust := stack.NewCustomer(t)
	stack.Fund(t, cust, 10000)
	cl := stack.NewAPIClient(t, cust)
	body["name"], body["external_ref"] = "e2e", uuid.NewString()
	a := stack.CreateAgent(t, cl, cust, body)
	stack.AllocateToAgent(t, cl, a.Agent.ID, allocated)
	return cust, cl, a
}

func wantAgentHeld(t *testing.T, cl harness.APIClient, agentID, after string, held int64) {
	t.Helper()
	if b := stack.GetAgent(t, cl, agentID).Balance; b.Posted != 4000 || b.Held != held {
		t.Errorf("after %s: agent balance posted %d held %d, want 4000 and %d", after, b.Posted, b.Held, held)
	}
}

// Agent rules: a merchant off the agent's list is 57, an amount over its limit 61, frozen 62 and past its expiry 54, in that
// order, and none of them leaves a hold on the funded agent. Every probe is over the limit or off the list, so a probe
// that arrives before policy has caught up is declined and never approved.
func TestAgentRules_Scenario(t *testing.T) {
	expires := time.Now().Add(50 * time.Second)
	_, cl, a := agentWithFunds(t, 4000, map[string]any{
		"per_txn_limit_minor": 1000, "allowed_merchants": []string{coffeeShop}, "expires_at": expires.UTC().Format(time.RFC3339),
	})
	id, card := a.Agent.ID, a.Card

	stack.ProbeUntil(t, card, 450, grocer, "57")
	wantAgentHeld(t, cl, id, "a merchant off its list", 0)

	if got := stack.Authorize(t, card, 2000, coffeeShop).ResponseCode; got != "61" {
		t.Errorf("an amount over its limit answered %q, want 61", got)
	}
	wantAgentHeld(t, cl, id, "an amount over its limit", 0)

	stack.PatchAgent(t, cl, id, map[string]any{"status": "frozen"})
	stack.ProbeUntil(t, card, 2000, coffeeShop, "62")
	wantAgentHeld(t, cl, id, "a frozen agent", 0)
	if time.Until(expires) < 5*time.Second {
		t.Fatal("the agent expired before the frozen step finished: the run is too slow for this test's 50 second expiry")
	}

	stack.PatchAgent(t, cl, id, map[string]any{"status": "active"})
	stack.ProbeUntil(t, card, 2000, coffeeShop, "54")
	wantAgentHeld(t, cl, id, "an expired agent", 0)
}

// Acquirer authorization: the shop pays an agent with a one-time token and never sees the card number; the token works
// once, a second use is refused without a card message, and reversing the authorization releases the agent's hold.
func TestAcquirer_Authorize_TokenSpendsAgentBalanceOnce(t *testing.T) {
	_, cl, a := agentWithFunds(t, 4000, map[string]any{"per_txn_limit_minor": 1000, "allowed_merchants": []string{shop3}})
	stack.ProbeUntil(t, a.Card, 2000, shop3, "61")

	session := harness.NewSession()
	token := stack.PaymentToken(t, a.Card, shop3, session, 1000)
	auth := stack.AcquirerAuthorize(t, shop3, token, session, 450, 200)
	if !auth.Approved || auth.ResponseCode != "00" || len(auth.ApprovalCode) != 6 || auth.LifecycleID == "" {
		t.Fatalf("authorization %+v, want approved with code 00, a six-character approval code and a lifecycle", auth)
	}
	wantAgentHeld(t, cl, a.Agent.ID, "the authorization", 450)

	stack.AcquirerAuthorize(t, shop3, token, session, 450, 422)
	wantAgentHeld(t, cl, a.Agent.ID, "reusing the token", 450)

	if code := stack.AcquirerReverse(t, auth.LifecycleID); code != "00" {
		t.Fatalf("reversal answered %q, want 00", code)
	}
	harness.Eventually(t, "the agent's hold released after the reversal", 15*time.Second, func() bool {
		return stack.GetAgent(t, cl, a.Agent.ID).Balance.Held == 0
	})
}

// API client: a client with the agents scope gets a token and can run agents, but not issue a card on the main account;
// its secret is in the create reply only (not in a repeat of the create, not in the list); once revoked it gets no new token.
func TestScenario_APIClient(t *testing.T) {
	cust := stack.NewCustomer(t)
	key := uuid.NewString()
	created, _ := stack.CreateAPIClient(t, cust, key)
	if created.Secret == "" || created.Status != "active" || !slices.Equal(created.Scopes, []string{"agents"}) {
		t.Fatalf("created client %s has status %q, scopes %v, secret present %v; want an active client with the agents scope and a secret",
			created.ID, created.Status, created.Scopes, created.Secret != "")
	}
	token := stack.ClientToken(t, created.ID, created.Secret, http.StatusOK)
	cl := harness.APIClient{ID: created.ID, Token: token}

	stack.CreateAgent(t, cl, cust, map[string]any{"name": "e2e", "external_ref": uuid.NewString()})
	stack.IssueCardAs(t, cl, cust, http.StatusForbidden)

	again, raw := stack.CreateAPIClient(t, cust, key)
	if again.ID != created.ID || again.Secret != "" || strings.Contains(string(raw), created.Secret) {
		t.Errorf("repeat of the create answered %s, want the same client without its secret", raw)
	}
	if list := stack.ListAPIClients(t, cust); strings.Contains(string(list), created.Secret) {
		t.Errorf("the client list carries the secret: %s", list)
	}

	if revoked := stack.RevokeAPIClient(t, cust, created.ID); revoked.Status != "revoked" || revoked.Secret != "" {
		t.Errorf("revoked client has status %q and secret present %v, want revoked without a secret", revoked.Status, revoked.Secret != "")
	}
	stack.ClientToken(t, created.ID, created.Secret, http.StatusUnauthorized)
	if list := stack.ListAPIClients(t, cust); strings.Contains(string(list), created.Secret) {
		t.Errorf("the client list carries the secret after the revoke: %s", list)
	}
}

// Agent sub-accounts: $100 split into agents A ($50) and B ($20), each create sent twice. A tap on an agent card spends
// only that agent's sub-account: A holds $35 while the main balance has $30 left, B declines the same tap with 51, and
// a $40 top-up for B is refused because the main balance cannot cover it. The books balance throughout.
func TestScenario_AgentSubAccounts(t *testing.T) {
	cust := stack.NewCustomer(t)
	stack.Fund(t, cust, 10000)
	cl := stack.NewAPIClient(t, cust)
	create := func(name string, opening int64) harness.AgentWithCard {
		body := map[string]any{"name": name, "external_ref": uuid.NewString(), "opening_allocation_minor": opening}
		first := stack.CreateAgent(t, cl, cust, body)
		repeat := stack.CreateAgentWant(t, cl, cust, body, http.StatusOK)
		if repeat.Agent.ID != first.Agent.ID || repeat.Card.Number != "" || repeat.Agent.Allocation.Status != "allocated" {
			t.Fatalf("repeat of the create for %s answered %+v, want the same agent, an allocated opening and no card number", name, repeat)
		}
		return first
	}
	a, b := create("A", 5000), create("B", 2000)

	if agents := stack.ListAgents(t, cl, cust); len(agents) != 2 {
		t.Errorf("%d agents on the account, want 2", len(agents))
	}
	for _, c := range []struct {
		name  string
		agent harness.AgentWithCard
		want  int64
	}{{"A", a, 5000}, {"B", b, 2000}} {
		var allocations int
		var amount int64
		for _, tx := range stack.AgentActivity(t, cl, c.agent.Agent.ID).Transactions {
			if tx.Type == "agent_allocate" {
				allocations++
				amount = tx.AmountMinor
			}
		}
		if allocations != 1 || amount != c.want {
			t.Errorf("agent %s has %d allocations (last %d), want exactly one of %d", c.name, allocations, amount, c.want)
		}
	}

	stack.ProbeUntil(t, a.Card, 5001, coffeeShop, "51")
	stack.ProbeUntil(t, b.Card, 3500, coffeeShop, "51")
	tapA := stack.Authorize(t, a.Card, 3500, coffeeShop)
	if tapA.ResponseCode != "00" {
		t.Fatalf("a $35 tap on agent A answered %q, want 00", tapA.ResponseCode)
	}
	if got := stack.Authorize(t, b.Card, 3500, coffeeShop).ResponseCode; got != "51" {
		t.Errorf("a $35 tap on agent B answered %q, want 51", got)
	}
	stack.AllocateToAgentWant(t, cl, b.Agent.ID, 4000, http.StatusUnprocessableEntity)
	if got := stack.Authorize(t, b.Card, 3500, coffeeShop).ResponseCode; got != "51" {
		t.Errorf("a $35 tap on agent B after the refused top-up answered %q, want 51", got)
	}

	wantBalance(t, cust, 3000, 0)
	if holds := stack.Holds(t, cust); len(holds) != 0 {
		t.Errorf("main account holds %+v, want none: the tap belongs to the agent's sub-account", holds)
	}
	if holds := stack.AgentActivity(t, cl, a.Agent.ID).Holds; len(holds) != 1 || holds[0].HeldMinor != 3500 || holds[0].LifecycleID != tapA.LifecycleID {
		t.Errorf("agent A holds %+v, want one of $35 on lifecycle %s", holds, tapA.LifecycleID)
	}
	if holds := stack.AgentActivity(t, cl, b.Agent.ID).Holds; len(holds) != 0 {
		t.Errorf("agent B holds %+v, want none", holds)
	}
	wantAgentBalance(t, cl, a.Agent.ID, "A", 5000, 3500)
	wantAgentBalance(t, cl, b.Agent.ID, "B", 2000, 0)
	if tb := stack.TrialBalance(t); !tb.Balanced {
		t.Errorf("trial balance: debit-normal %d, credit-normal %d, want equal", tb.DebitNormalMinor, tb.CreditNormalMinor)
	}
}

func wantAgentBalance(t *testing.T, cl harness.APIClient, agentID, name string, posted, held int64) {
	t.Helper()
	if b := stack.GetAgent(t, cl, agentID).Balance; b.Posted != posted || b.Held != held || b.Available != posted-held {
		t.Errorf("agent %s balance %+v, want posted %d held %d", name, b, posted, held)
	}
}
