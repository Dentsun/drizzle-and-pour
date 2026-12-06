//go:build e2e

package e2e

import (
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
