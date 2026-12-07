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

// subaccountWithFunds signs a customer up, funds the account, and lets an API client create a sub-account holding allocated.
func subaccountWithFunds(t *testing.T, allocated int64, body map[string]any) (harness.Customer, harness.APIClient, harness.SubaccountWithCard) {
	t.Helper()
	cust := stack.NewCustomer(t)
	stack.Fund(t, cust, 10000)
	cl := stack.NewAPIClient(t, cust)
	body["name"], body["reference"] = "e2e", uuid.NewString()
	a := stack.CreateSubaccount(t, cl, cust, body)
	stack.AllocateToSubaccount(t, cl, a.Subaccount.ID, allocated)
	return cust, cl, a
}

func wantSubaccountHeld(t *testing.T, cl harness.APIClient, subaccountID, after string, held int64) {
	t.Helper()
	if b := stack.GetSubaccount(t, cl, subaccountID).Balance; b.Posted != 4000 || b.Held != held {
		t.Errorf("after %s: sub-account balance posted %d held %d, want 4000 and %d", after, b.Posted, b.Held, held)
	}
}

// Sub-account rules: a merchant off the sub-account's list is 57, an amount over its limit 61, frozen 62 and past its expiry 54, in that
// order, and none of them leaves a hold on the funded sub-account. Every probe is over the limit or off the list, so a probe
// that arrives before policy has caught up is declined and never approved.
func TestSubaccountRules_Scenario(t *testing.T) {
	expires := time.Now().Add(50 * time.Second)
	_, cl, a := subaccountWithFunds(t, 4000, map[string]any{
		"per_txn_limit_minor": 1000, "allowed_merchants": []string{coffeeShop}, "expires_at": expires.UTC().Format(time.RFC3339),
	})
	id, card := a.Subaccount.ID, a.Card

	stack.ProbeUntil(t, card, 450, grocer, "57")
	wantSubaccountHeld(t, cl, id, "a merchant off its list", 0)

	if got := stack.Authorize(t, card, 2000, coffeeShop).ResponseCode; got != "61" {
		t.Errorf("an amount over its limit answered %q, want 61", got)
	}
	wantSubaccountHeld(t, cl, id, "an amount over its limit", 0)

	stack.PatchSubaccount(t, cl, id, map[string]any{"status": "frozen"})
	stack.ProbeUntil(t, card, 2000, coffeeShop, "62")
	wantSubaccountHeld(t, cl, id, "a frozen sub-account", 0)
	if time.Until(expires) < 5*time.Second {
		t.Fatal("the sub-account expired before the frozen step finished: the run is too slow for this test's 50 second expiry")
	}

	stack.PatchSubaccount(t, cl, id, map[string]any{"status": "active"})
	stack.ProbeUntil(t, card, 2000, coffeeShop, "54")
	wantSubaccountHeld(t, cl, id, "an expired sub-account", 0)
}

// Acquirer authorization: the shop pays a sub-account with a one-time token and never sees the card number; the token works
// once, a second use is refused without a card message, and reversing the authorization releases the sub-account's hold.
func TestAcquirer_Authorize_TokenSpendsSubaccountBalanceOnce(t *testing.T) {
	_, cl, a := subaccountWithFunds(t, 4000, map[string]any{"per_txn_limit_minor": 1000, "allowed_merchants": []string{shop3}})
	stack.ProbeUntil(t, a.Card, 2000, shop3, "61")

	session := harness.NewSession()
	token := stack.PaymentToken(t, a.Card, shop3, session, 1000)
	auth := stack.AcquirerAuthorize(t, shop3, token, session, 450, 200)
	if !auth.Approved || auth.ResponseCode != "00" || len(auth.ApprovalCode) != 6 || auth.LifecycleID == "" {
		t.Fatalf("authorization %+v, want approved with code 00, a six-character approval code and a lifecycle", auth)
	}
	wantSubaccountHeld(t, cl, a.Subaccount.ID, "the authorization", 450)

	stack.AcquirerAuthorize(t, shop3, token, session, 450, 422)
	wantSubaccountHeld(t, cl, a.Subaccount.ID, "reusing the token", 450)

	if code := stack.AcquirerReverse(t, auth.LifecycleID); code != "00" {
		t.Fatalf("reversal answered %q, want 00", code)
	}
	harness.Eventually(t, "the sub-account's hold released after the reversal", 15*time.Second, func() bool {
		return stack.GetSubaccount(t, cl, a.Subaccount.ID).Balance.Held == 0
	})
}

// API client: a client with the sub-accounts scope gets a token and can run sub-accounts, but not issue a card on the main account;
// its secret is in the create reply only (not in a repeat of the create, not in the list); once revoked it gets no new token.
func TestScenario_APIClient(t *testing.T) {
	cust := stack.NewCustomer(t)
	key := uuid.NewString()
	created, _ := stack.CreateAPIClient(t, cust, key)
	if created.Secret == "" || created.Status != "active" || !slices.Equal(created.Scopes, []string{"sub-accounts"}) {
		t.Fatalf("created client %s has status %q, scopes %v, secret present %v; want an active client with the sub-accounts scope and a secret",
			created.ID, created.Status, created.Scopes, created.Secret != "")
	}
	token := stack.ClientToken(t, created.ID, created.Secret, http.StatusOK)
	cl := harness.APIClient{ID: created.ID, Token: token}

	stack.CreateSubaccount(t, cl, cust, map[string]any{"name": "e2e", "reference": uuid.NewString()})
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

// Sub-accounts: $100 split into sub-accounts A ($50) and B ($20), each create sent twice. A tap on a sub-account's card spends
// only that sub-account: A holds $35 while the main balance has $30 left, B declines the same tap with 51, and
// a $40 top-up for B is refused because the main balance cannot cover it. The books balance throughout.
func TestScenario_SubAccounts(t *testing.T) {
	cust := stack.NewCustomer(t)
	stack.Fund(t, cust, 10000)
	cl := stack.NewAPIClient(t, cust)
	create := func(name string, opening int64) harness.SubaccountWithCard {
		body := map[string]any{"name": name, "reference": uuid.NewString(), "opening_allocation_minor": opening}
		first := stack.CreateSubaccount(t, cl, cust, body)
		repeat := stack.CreateSubaccountWant(t, cl, cust, body, http.StatusOK)
		if repeat.Subaccount.ID != first.Subaccount.ID || repeat.Card.Number != "" || repeat.Subaccount.Allocation.Status != "allocated" {
			t.Fatalf("repeat of the create for %s answered %+v, want the same sub-account, an allocated opening and no card number", name, repeat)
		}
		return first
	}
	a, b := create("A", 5000), create("B", 2000)

	if subaccounts := stack.ListSubaccounts(t, cl, cust); len(subaccounts) != 2 {
		t.Errorf("%d sub-accounts on the account, want 2", len(subaccounts))
	}
	for _, c := range []struct {
		name       string
		subaccount harness.SubaccountWithCard
		want       int64
	}{{"A", a, 5000}, {"B", b, 2000}} {
		var allocations int
		var amount int64
		for _, tx := range stack.SubaccountActivity(t, cl, c.subaccount.Subaccount.ID).Transactions {
			if tx.Type == "subaccount_allocate" {
				allocations++
				amount = tx.AmountMinor
			}
		}
		if allocations != 1 || amount != c.want {
			t.Errorf("sub-account %s has %d allocations (last %d), want exactly one of %d", c.name, allocations, amount, c.want)
		}
	}

	stack.ProbeUntil(t, a.Card, 5001, coffeeShop, "51")
	stack.ProbeUntil(t, b.Card, 3500, coffeeShop, "51")
	tapA := stack.Authorize(t, a.Card, 3500, coffeeShop)
	if tapA.ResponseCode != "00" {
		t.Fatalf("a $35 tap on sub-account A answered %q, want 00", tapA.ResponseCode)
	}
	if got := stack.Authorize(t, b.Card, 3500, coffeeShop).ResponseCode; got != "51" {
		t.Errorf("a $35 tap on sub-account B answered %q, want 51", got)
	}
	stack.AllocateToSubaccountWant(t, cl, b.Subaccount.ID, 4000, http.StatusUnprocessableEntity)
	if got := stack.Authorize(t, b.Card, 3500, coffeeShop).ResponseCode; got != "51" {
		t.Errorf("a $35 tap on sub-account B after the refused top-up answered %q, want 51", got)
	}

	wantBalance(t, cust, 3000, 0)
	if holds := stack.Holds(t, cust); len(holds) != 0 {
		t.Errorf("main account holds %+v, want none: the tap belongs to the sub-account", holds)
	}
	if holds := stack.SubaccountActivity(t, cl, a.Subaccount.ID).Holds; len(holds) != 1 || holds[0].HeldMinor != 3500 || holds[0].LifecycleID != tapA.LifecycleID {
		t.Errorf("sub-account A holds %+v, want one of $35 on lifecycle %s", holds, tapA.LifecycleID)
	}
	if holds := stack.SubaccountActivity(t, cl, b.Subaccount.ID).Holds; len(holds) != 0 {
		t.Errorf("sub-account B holds %+v, want none", holds)
	}
	wantSubaccountBalance(t, cl, a.Subaccount.ID, "A", 5000, 3500)
	wantSubaccountBalance(t, cl, b.Subaccount.ID, "B", 2000, 0)
	if tb := stack.TrialBalance(t); !tb.Balanced {
		t.Errorf("trial balance: debit-normal %d, credit-normal %d, want equal", tb.DebitNormalMinor, tb.CreditNormalMinor)
	}
}

func wantSubaccountBalance(t *testing.T, cl harness.APIClient, subaccountID, name string, posted, held int64) {
	t.Helper()
	if b := stack.GetSubaccount(t, cl, subaccountID).Balance; b.Posted != posted || b.Held != held || b.Available != posted-held {
		t.Errorf("sub-account %s balance %+v, want posted %d held %d", name, b, posted, held)
	}
}
