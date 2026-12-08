//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The outside-merchant journey: a shop that is not one of the simulator's stores charges an agent's card through the
// acquirer API, and the payment reaches the ledger the same way a store's does, through the network's own clearing file.

const (
	agentCardPrefix = "999943"

	// An agent card's purchase of $35.00 takes the agent tier, 2.50% plus $0.10: (3500*250+5000)/10000 + 10. The same
	// purchase on a main-range card, online at a merchant with no category rate, takes 1.65% plus $0.15: (3500*165+5000)/10000 + 15.
	agentTierInterchange  = 98
	onlineTierInterchange = 73

	// closingWait covers accounts-api's closing job, which runs once a minute.
	closingWait = 3 * time.Minute
)

// agentWithFunds creates a customer with $100.00 and an agent card holding $50.00 that only the outside shop may charge
// up to $40.00 at a time, and waits until policy knows the card. The wait probes above the limit, so it never approves.
func agentWithFunds(t *testing.T) (harness.Customer, harness.APIClient, harness.SubaccountWithCard) {
	t.Helper()
	cust, cl, a := subaccountWithFunds(t, 5000, map[string]any{"per_txn_limit_minor": 4000, "allowed_merchants": []string{shop3}})
	if !strings.HasPrefix(a.Card.Number, agentCardPrefix) {
		t.Fatalf("the agent's card is in range %.6s, want %s", a.Card.Number, agentCardPrefix)
	}
	stack.ProbeUntil(t, a.Card, 4500, shop3, "61")
	wantSubaccountBalance(t, cl, a.Subaccount.ID, "A", 5000, 0)
	wantBalance(t, cust, 5000, 0)
	return cust, cl, a
}

// shopAuthorizes swaps the card for a one-time token and authorizes amountMinor through the acquirer API.
func shopAuthorizes(t *testing.T, card harness.Card, amountMinor int64) (token, session string, auth harness.AcquirerAuthorization) {
	t.Helper()
	session = harness.NewSession()
	token = stack.PaymentToken(t, card, shop3, session, amountMinor)
	auth = stack.AcquirerAuthorize(t, shop3, token, session, amountMinor, http.StatusOK)
	if !auth.Approved || auth.ResponseCode != "00" || auth.LifecycleID == "" {
		t.Fatalf("authorization %+v, want approved with code 00 and a lifecycle", auth)
	}
	return token, session, auth
}

// Token, authorize, reuse refused, capture, close the day, close the agent: a $35.00 session on agent A's $50.00 holds $35.00
// on A and nothing on the main account; the token's second use is refused; the capture clears through the file and posts
// to A, leaving $15.00; closing A returns the $15.00 to the main balance. The books balance.
func TestScenario_OutsideMerchant_TokenAuthorizeCaptureClose(t *testing.T) {
	cust, cl, a := agentWithFunds(t)
	id := a.Subaccount.ID

	token, session, auth := shopAuthorizes(t, a.Card, 3500)
	wantSubaccountBalance(t, cl, id, "A", 5000, 3500)
	wantBalance(t, cust, 5000, 0)

	if code := stack.AcquirerAuthorizeRefused(t, shop3, token, session, 450); code != "token_rejected" {
		t.Errorf("reusing the token answered %q, want token_rejected", code)
	}
	wantSubaccountBalance(t, cl, id, "A", 5000, 3500)

	stack.AcquirerCapture(t, auth.LifecycleID, 3500, true)
	d := closedDay(t)
	wantRecord(t, d, auth.LifecycleID, "purchase", 3500, "matched")
	wantSubaccountBalance(t, cl, id, "A", 1500, 0)
	wantBalance(t, cust, 5000, 0)
	wantNoHolds(t, cust)
	if holds := stack.SubaccountActivity(t, cl, id).Holds; len(holds) != 0 {
		t.Errorf("agent A holds %+v after the capture, want none", holds)
	}

	if got := stack.CloseSubaccount(t, cl, id); got.Status != "closing" {
		t.Fatalf("closing agent A answered status %q, want closing", got.Status)
	}
	harness.Eventually(t, "agent A closed and its remainder returned", closingWait, func() bool {
		return stack.GetSubaccount(t, cl, id).Status == "closed"
	})
	wantSubaccountBalance(t, cl, id, "A", 0, 0)
	wantBalance(t, cust, 6500, 0)
	wantBalancedLedger(t)
}

// Reused token: a token works once. Its second use is refused with token_rejected before any card message: a card message
// for $4.50 would have been approved and held, and agent A still holds only the first authorization. Reversing that
// authorization releases A's hold.
func TestScenario_OutsideMerchant_ReusedTokenRefused(t *testing.T) {
	_, cl, a := agentWithFunds(t)
	id := a.Subaccount.ID

	token, session, auth := shopAuthorizes(t, a.Card, 3500)
	if code := stack.AcquirerAuthorizeRefused(t, shop3, token, session, 450); code != "token_rejected" {
		t.Errorf("reusing the token answered %q, want token_rejected", code)
	}
	wantSubaccountBalance(t, cl, id, "A", 5000, 3500)
	if holds := stack.SubaccountActivity(t, cl, id).Holds; len(holds) != 1 || holds[0].LifecycleID != auth.LifecycleID || holds[0].HeldMinor != 3500 {
		t.Errorf("agent A holds %+v, want only the first authorization's $35.00 on lifecycle %s", holds, auth.LifecycleID)
	}

	if code := stack.AcquirerReverse(t, auth.LifecycleID); code != "00" {
		t.Fatalf("reversal answered %q, want 00", code)
	}
	harness.Eventually(t, "agent A's hold released after the reversal", 15*time.Second, func() bool {
		return stack.GetSubaccount(t, cl, id).Balance.Held == 0
	})
}

// Agent tier: the same $35.00 purchase at the same shop through the acquirer API clears with 98 cents of interchange on an
// agent's card and 73 on a main-range card, and pour and network-sim agree on the day's net.
func TestScenario_OutsideMerchant_CaptureUsesAgentTier(t *testing.T) {
	stack.SetInterchange(t, "rules")
	t.Cleanup(func() { stack.SetInterchange(t, "off") })
	_, _, agent := agentWithFunds(t)
	_, mainCard := funded(t, 10000)

	_, _, agentAuth := shopAuthorizes(t, agent.Card, 3500)
	_, _, mainAuth := shopAuthorizes(t, mainCard, 3500)
	stack.AcquirerCapture(t, agentAuth.LifecycleID, 3500, true)
	stack.AcquirerCapture(t, mainAuth.LifecycleID, 3500, true)

	d := closedDay(t)
	if got := wantRecord(t, d, agentAuth.LifecycleID, "purchase", 3500, "matched").GetInterchangeMinor(); got != agentTierInterchange {
		t.Errorf("the agent card's capture carries %d interchange, want %d", got, agentTierInterchange)
	}
	if got := wantRecord(t, d, mainAuth.LifecycleID, "purchase", 3500, "matched").GetInterchangeMinor(); got != onlineTierInterchange {
		t.Errorf("the main card's capture carries %d interchange, want %d", got, onlineTierInterchange)
	}
	if d.Batch.GetNetMinor() != d.NetMinor {
		t.Errorf("net: pour %d, network-sim %d, want equal", d.Batch.GetNetMinor(), d.NetMinor)
	}
	wantBalancedLedger(t)
}
