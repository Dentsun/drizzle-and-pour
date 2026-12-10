//go:build integration

package service_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"pgregory.net/rapid"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

func (e *env) summarize(ctx context.Context, code string) (*ledgerv1.SummarizeCustomerResponse, error) {
	return e.client.SummarizeCustomer(ctx, &ledgerv1.SummarizeCustomerRequest{AccountCode: code})
}

// requireSummaryMatchesBalances checks a summary against the per-account GetBalance replies of main and subs.
func requireSummaryMatchesBalances(t interface {
	Helper()
	Fatalf(string, ...any)
}, ctx context.Context, client ledgerv1.LedgerServiceClient, main string, subs []string) {
	t.Helper()
	sum, err := client.SummarizeCustomer(ctx, &ledgerv1.SummarizeCustomerRequest{AccountCode: main})
	if err != nil {
		t.Fatalf("summarize %s: %v", main, err)
	}
	var posted, held int64
	var mainBalance *ledgerv1.Balance
	for i, code := range append([]string{main}, subs...) {
		resp, err := client.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: code}})
		if err != nil {
			t.Fatalf("get balance %s: %v", code, err)
		}
		if i == 0 {
			mainBalance = resp.GetBalance()
		}
		posted += resp.GetBalance().GetPostedMinor()
		held += resp.GetBalance().GetHeldMinor()
	}
	got := sum.GetMain()
	if got.GetAccountId() != mainBalance.GetAccountId() || got.GetPostedMinor() != mainBalance.GetPostedMinor() ||
		got.GetHeldMinor() != mainBalance.GetHeldMinor() || got.GetAvailableMinor() != mainBalance.GetAvailableMinor() {
		t.Fatalf("main = %v, want GetBalance's %v", got, mainBalance)
	}
	if sum.GetTotalPostedMinor() != posted || sum.GetTotalHeldMinor() != held {
		t.Fatalf("totals posted %d held %d, want the per-account sums %d and %d", sum.GetTotalPostedMinor(), sum.GetTotalHeldMinor(), posted, held)
	}
	if int(sum.GetSubaccountCount()) != len(subs) || sum.GetCurrency() != "USD" {
		t.Fatalf("subaccount_count %d currency %q, want %d and USD", sum.GetSubaccountCount(), sum.GetCurrency(), len(subs))
	}
}

func TestSummarizeCustomer_MainAndThreeSubaccountsWithHolds(t *testing.T) {
	e := newEnv(t)
	main := "customer:carol"
	subs := []string{main + ":agent:a", main + ":agent:b", main + ":agent:c"}
	e.mustCreate(t, main)
	for _, s := range subs {
		e.mustCreate(t, s)
	}
	e.mustPost(t, "fund-carol", "deposit_usdc", debit("deposit_usdc", 10_000), credit(main, 10_000))
	for i, s := range subs {
		e.mustPost(t, fmt.Sprintf("alloc-%d", i), "agent_allocate", debit(main, int64(1000*(i+1))), credit(s, int64(1000*(i+1))))
	}
	for i, code := range append([]string{main}, subs...) {
		if _, err := e.place(ctxT(t), fmt.Sprintf("hold-%d", i), e.balance(t, code).AccountId, fmt.Sprintf("L%d", i), int64(100*(i+1))); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := e.summarize(ctxT(t), main)
	if err != nil {
		t.Fatal(err)
	}
	// Main keeps 4000 of 10000 and holds 100; the subs hold 1000, 2000, 3000 with holds of 200, 300, 400.
	if m := sum.GetMain(); m.GetPostedMinor() != 4000 || m.GetHeldMinor() != 100 || m.GetAvailableMinor() != 3900 {
		t.Fatalf("main = %v, want posted 4000 held 100 available 3900", m)
	}
	if sum.GetTotalPostedMinor() != 10_000 || sum.GetTotalHeldMinor() != 1000 || sum.GetSubaccountCount() != 3 {
		t.Fatalf("totals posted %d held %d subs %d, want 10000, 1000, 3", sum.GetTotalPostedMinor(), sum.GetTotalHeldMinor(), sum.GetSubaccountCount())
	}
	requireSummaryMatchesBalances(t, ctxT(t), e.client, main, subs)
}

func TestSummarizeCustomer_NoSubaccounts(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:dave")
	e.mustPost(t, "fund-dave", "deposit_usdc", debit("deposit_usdc", 700), credit("customer:dave", 700))
	sum, err := e.summarize(ctxT(t), "customer:dave")
	if err != nil {
		t.Fatal(err)
	}
	if sum.GetTotalPostedMinor() != 700 || sum.GetTotalHeldMinor() != 0 || sum.GetSubaccountCount() != 0 || sum.GetMain().GetAvailableMinor() != 700 {
		t.Fatalf("summary = %v, want 700 posted, nothing held, no sub-accounts", sum)
	}
}

// A code may hold '_' and '%', and one customer's ID may start with another's: neither pulls in a stranger's accounts.
func TestSummarizeCustomer_OnlyThatCustomersAccounts(t *testing.T) {
	e := newEnv(t)
	for _, code := range []string{"customer:a_b", "customer:a_b:agent:x", "customer:aXb", "customer:aXb:agent:x", "customer:a%", "customer:a_bc", "customer:a_bc:agent:x"} {
		e.mustCreate(t, code)
		e.mustPost(t, "fund-"+code, "deposit_usdc", debit("deposit_usdc", 100), credit(code, 100))
	}
	sum, err := e.summarize(ctxT(t), "customer:a_b")
	if err != nil {
		t.Fatal(err)
	}
	if sum.GetTotalPostedMinor() != 200 || sum.GetSubaccountCount() != 1 {
		t.Fatalf("customer:a_b totals posted %d over %d sub-accounts, want 200 over 1", sum.GetTotalPostedMinor(), sum.GetSubaccountCount())
	}
}

func TestSummarizeCustomer_RefusesUnknownAndNonMainCodes(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:erin")
	e.mustCreate(t, "customer:erin:agent:bot")
	_, err := e.summarize(ctxT(t), "customer:nobody")
	requireRefusal(t, err, codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND)
	for _, code := range []string{"", "customer:erin:agent:bot", "treasury_usdc", "customer:", "customer:a b"} {
		if _, err := e.summarize(ctxT(t), code); status.Code(err) != codes.InvalidArgument {
			t.Errorf("summarize %q: got %v, want InvalidArgument", code, err)
		}
	}
}

// The summary equals the sum of the per-account GetBalance replies for any allocation of money and holds across a
// main account and its sub-accounts, with a neighbour whose ID extends this customer's in the same database.
func TestProperty_SummaryEqualsSumOfBalances(t *testing.T) {
	e := propEnv(t)
	var seq atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		ctx := ctxT(t)
		prefix := fmt.Sprintf("customer:sum%d", seq.Add(1))
		create := func(code string) string {
			resp, err := e.client.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: code})
			if err != nil {
				rt.Fatalf("create %s: %v", code, err)
			}
			return resp.GetAccount().GetId()
		}
		var keys int
		post := func(typ string, entries ...*ledgerv1.Entry) {
			keys++
			_, err := e.client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
				IdempotencyKey: fmt.Sprintf("%s-%d", prefix, keys), Type: typ, BusinessDate: "2026-12-04", Entries: entries,
			})
			if err != nil && status.Code(err) != codes.FailedPrecondition {
				rt.Fatalf("post %s: %v", typ, err)
			}
		}

		ids := map[string]string{prefix: create(prefix)}
		subs := make([]string, rapid.IntRange(0, 4).Draw(rt, "subs"))
		for i := range subs {
			subs[i] = fmt.Sprintf("%s:agent:a%d", prefix, i)
			ids[subs[i]] = create(subs[i])
		}
		neighbour := prefix + "x" // every prefix ends in a digit, so no later prefix is a neighbour
		create(neighbour)
		create(neighbour + ":agent:a0")
		post("deposit_usdc", debit("deposit_usdc", 5000), credit(neighbour, 5000))
		funds := rapid.Int64Range(1, 100_000).Draw(rt, "funds")
		post("deposit_usdc", debit("deposit_usdc", funds), credit(prefix, funds))

		all := append([]string{prefix}, subs...)
		for i, n := 0, rapid.IntRange(0, 12).Draw(rt, "ops"); i < n; i++ {
			amount := rapid.Int64Range(1, 50_000).Draw(rt, "amount")
			target := rapid.SampledFrom(all).Draw(rt, "account")
			switch kind := rapid.SampledFrom([]string{"allocate", "return", "hold"}).Draw(rt, "kind"); {
			case kind == "hold":
				keys++
				_, err := e.place(ctx, fmt.Sprintf("%s-%d", prefix, keys), ids[target], fmt.Sprintf("%s-L%d", prefix, keys), amount)
				if err != nil && status.Code(err) != codes.FailedPrecondition {
					rt.Fatalf("hold: %v", err)
				}
			case target == prefix:
			case kind == "allocate":
				post("agent_allocate", debit(prefix, amount), credit(target, amount))
			default:
				post("agent_return", debit(target, amount), credit(prefix, amount))
			}
		}
		requireSummaryMatchesBalances(rt, ctx, e.client, prefix, subs)
	})
}
