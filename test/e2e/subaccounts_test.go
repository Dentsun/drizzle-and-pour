//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/scenarios"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const shop3 = scenarios.OutsideShop // MCC 5651, the outside merchant of the acquirer API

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

// Agent rules: a merchant off the sub-account's list is 57, an amount over its limit 61, frozen 62 and past its expiry
// 54, in that order, and none of them leaves a hold on the funded sub-account. The steps are apps/drizzlectl/scenarios'.
func TestSubaccountRules_Scenario(t *testing.T) {
	played(t, scenarios.AgentRules)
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
// The steps are apps/drizzlectl/scenarios'.
func TestScenario_APIClient(t *testing.T) {
	played(t, scenarios.APIClient)
}

// Sub-accounts: $100 split into sub-accounts A ($50) and B ($20), each create sent twice. A tap on a sub-account's card spends
// only that sub-account: A holds $35 while the main balance has $30 left, B declines the same tap with 51, and
// a $40 top-up for B is refused because the main balance cannot cover it (the steps of apps/drizzlectl/scenarios). The
// books balance throughout.
func TestScenario_SubAccounts(t *testing.T) {
	played(t, scenarios.SubAccounts)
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
