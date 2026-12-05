//go:build integration

package service_test

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

// The design's worked example, steps 1-3 and 5-6 (no holds yet), in cents.
func TestPostTransaction_WorkedExample(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")

	type step struct {
		key, typ string
		entries  []*ledgerv1.Entry
		balances map[string]int64
	}
	steps := []step{
		{"cap-1", "capital", []*ledgerv1.Entry{debit("treasury_usdc", 100000), credit("equity_capital", 100000)},
			map[string]int64{"treasury_usdc": 100000, "equity_capital": 100000}},
		{"dep-1", "deposit_usdc", []*ledgerv1.Entry{debit("deposit_usdc", 10000), credit("customer:alice", 10000)},
			map[string]int64{"deposit_usdc": 10000, "customer:alice": 10000}},
		{"sweep-1", "sweep", []*ledgerv1.Entry{debit("treasury_usdc", 10000), credit("deposit_usdc", 10000)},
			map[string]int64{"treasury_usdc": 110000, "deposit_usdc": 0}},
		{"clr-1", "clearing", []*ledgerv1.Entry{debit("customer:alice", 2200), credit("network_payable", 2162), credit("interchange_revenue", 38)},
			map[string]int64{"customer:alice": 7800, "network_payable": 2162, "interchange_revenue": 38}},
		{"set-1", "settlement", []*ledgerv1.Entry{debit("network_payable", 2162), credit("treasury_usdc", 2162)},
			map[string]int64{"network_payable": 0, "treasury_usdc": 107838}},
	}
	for _, s := range steps {
		e.mustPost(t, s.key, s.typ, s.entries...)
		for code, want := range s.balances {
			if got := e.posted(t, code); got != want {
				t.Errorf("after %s: %s = %d, want %d", s.key, code, got, want)
			}
		}
		e.assertTrialBalance(t)
	}
	if got := e.assertTrialBalance(t); got != 107838 {
		t.Errorf("final trial balance %d, want 107838 (= 100000 + 7800 + 38)", got)
	}
	if got := e.count(t, "entries"); got != 11 {
		t.Errorf("%d entries stored, want 11", got)
	}
}

func TestPostTransaction_ReturnsTheStoredTransaction(t *testing.T) {
	e := newEnv(t)
	resp, err := e.post(ctxT(t), "cap-1", "capital", reference(t, map[string]any{"tx_hash": "0xabc"}),
		debit("treasury_usdc", 500), credit("equity_capital", 500))
	if err != nil {
		t.Fatal(err)
	}
	tx := resp.Transaction
	if tx.Id == "" || tx.Type != "capital" || tx.BusinessDate != "2026-12-04" || len(tx.Entries) != 2 || tx.CreatedAt == nil {
		t.Fatalf("unexpected transaction %v", tx)
	}
	var stored string
	err = e.db.Owner.QueryRow(ctxT(t), `select reference ->> 'tx_hash' from transactions where id = $1`, tx.Id).Scan(&stored)
	if err != nil || stored != "0xabc" {
		t.Fatalf("stored reference tx_hash = %q, %v", stored, err)
	}
}

func TestPostTransaction_UnbalancedIsRefusedAsUnbalanced(t *testing.T) {
	e := newEnv(t)
	for name, entries := range map[string][]*ledgerv1.Entry{
		"debit 100, credit 99": {debit("treasury_usdc", 100), credit("equity_capital", 99)},
		"one entry":            {debit("treasury_usdc", 100)},
		"no entries":           nil,
	} {
		_, err := e.post(ctxT(t), "k-"+name, "capital", nil, entries...)
		if status.Code(err) != codes.InvalidArgument || service.ReasonOf(err) != ledgerv1.Reason_REASON_UNBALANCED {
			t.Errorf("%s: got %v, want UNBALANCED", name, err)
		}
	}
	if n := e.count(t, "transactions"); n != 0 {
		t.Fatalf("%d transactions written by refused posts", n)
	}
}

func TestPostTransaction_MisfitIsInvalidPosting(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	tests := map[string]struct {
		typ     string
		entries []*ledgerv1.Entry
	}{
		"capital credits a customer":   {"capital", []*ledgerv1.Entry{debit("treasury_usdc", 100), credit("customer:alice", 100)}},
		"deposit debits a customer":    {"deposit_usdc", []*ledgerv1.Entry{debit("customer:alice", 100), credit("deposit_usdc", 100)}},
		"unknown type":                 {"barter", []*ledgerv1.Entry{debit("treasury_usdc", 100), credit("equity_capital", 100)}},
		"zero amount":                  {"capital", []*ledgerv1.Entry{debit("treasury_usdc", 0), credit("equity_capital", 0)}},
		"unspecified direction":        {"capital", []*ledgerv1.Entry{{AccountCode: "treasury_usdc", AmountMinor: 100}, credit("equity_capital", 100)}},
		"clearing credits the network": {"clearing", []*ledgerv1.Entry{debit("network_payable", 100), credit("customer:alice", 100)}},
	}
	for name, tt := range tests {
		_, err := e.post(ctxT(t), "k-"+name, tt.typ, nil, tt.entries...)
		requireRefusal(t, err, codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	}
	if n := e.count(t, "transactions"); n != 0 {
		t.Fatalf("%d transactions written by refused posts", n)
	}
}

func TestPostTransaction_UnknownAccount(t *testing.T) {
	e := newEnv(t)
	_, err := e.post(ctxT(t), "k", "deposit_usdc", nil, debit("deposit_usdc", 100), credit("customer:ghost", 100))
	requireRefusal(t, err, codes.NotFound, ledgerv1.Reason_REASON_ACCOUNT_NOT_FOUND)
}

func TestPostTransaction_MalformedRequest(t *testing.T) {
	e := newEnv(t)
	entries := []*ledgerv1.Entry{debit("treasury_usdc", 100), credit("equity_capital", 100)}
	for name, req := range map[string]*ledgerv1.PostTransactionRequest{
		"no key":   {Type: "capital", BusinessDate: "2026-12-04", Entries: entries},
		"bad date": {IdempotencyKey: "k", Type: "capital", BusinessDate: "04/12/2026", Entries: entries},
	} {
		if _, err := e.client.PostTransaction(ctxT(t), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", name, err)
		}
	}
}

// Replaced in step 1.2, when a repeat returns the stored result.
func TestPostTransaction_RepeatKeyIsAlreadyExists(t *testing.T) {
	e := newEnv(t)
	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 100), credit("equity_capital", 100))
	_, err := e.post(ctxT(t), "cap-1", "capital", nil, debit("treasury_usdc", 100), credit("equity_capital", 100))
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("got %v, want AlreadyExists", err)
	}
	if n := e.count(t, "transactions"); n != 1 {
		t.Fatalf("%d transactions, want 1", n)
	}
	if got := e.posted(t, "treasury_usdc"); got != 100 {
		t.Fatalf("treasury_usdc = %d, want 100 (the repeat must not post)", got)
	}
}

func TestClearing_MayOverdrawACustomer(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 1000), credit("equity_capital", 1000))
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 100), credit("customer:alice", 100))
	e.mustPost(t, "clr-1", "clearing", debit("customer:alice", 250), credit("network_payable", 250))
	if got := e.posted(t, "customer:alice"); got != -150 {
		t.Fatalf("alice = %d, want -150 (clearing records money already owed)", got)
	}
	e.assertTrialBalance(t)
}

func TestCreateAccount_OnlyCustomerPrefix(t *testing.T) {
	e := newEnv(t)
	before := e.count(t, "accounts")

	resp, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: "customer:bob"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Account.Code != "customer:bob" || resp.Account.Kind != "liability" || resp.Account.Currency != "USD" || resp.Account.Id == "" {
		t.Fatalf("unexpected account %v", resp.Account)
	}
	if got := e.posted(t, "customer:bob"); got != 0 {
		t.Fatalf("a new account starts at 0, got %d", got)
	}

	for _, code := range []string{"treasury_usdc", "suspense", "vault:7", "customer:", "customer", "Customer:bob", ""} {
		_, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: code})
		requireRefusal(t, err, codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	}
	if got := e.count(t, "accounts"); got != before+1 {
		t.Fatalf("%d accounts, want %d: a refused code created an account", got, before+1)
	}

	// Until step 1.2 a repeated code is AlreadyExists.
	if _, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: "customer:bob"}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("repeat: got %v, want AlreadyExists", err)
	}
}

func TestAdjustment_RequiresReasonAndAuthorizer(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	entries := []*ledgerv1.Entry{debit("suspense", 100), credit("customer:alice", 100)}

	for name, ref := range map[string]map[string]any{
		"none":             nil,
		"no reason":        {"authorized_by": "ops-lead"},
		"no authorizer":    {"reason": "late tip"},
		"blank reason":     {"reason": " ", "authorized_by": "ops-lead"},
		"blank authorizer": {"reason": "late tip", "authorized_by": ""},
	} {
		var s = reference(t, ref)
		if ref == nil {
			s = nil
		}
		_, err := e.post(ctxT(t), "adj-"+name, "adjustment", s, entries...)
		requireRefusal(t, err, codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	}
	if n := e.count(t, "transactions"); n != 0 {
		t.Fatalf("%d transactions written by refused adjustments", n)
	}

	if _, err := e.post(ctxT(t), "adj-ok", "adjustment", reference(t, map[string]any{"reason": "late tip", "authorized_by": "ops-lead"}), entries...); err != nil {
		t.Fatal(err)
	}
	if got := e.posted(t, "customer:alice"); got != 100 {
		t.Fatalf("alice = %d, want 100", got)
	}
	e.assertTrialBalance(t)
}

func adjust(e *env, t *testing.T, key string, entries ...*ledgerv1.Entry) error {
	t.Helper()
	_, err := e.post(ctxT(t), key, "adjustment", reference(t, map[string]any{"reason": "correction", "authorized_by": "ops-lead"}), entries...)
	return err
}

func TestAdjustment_CustomerDebitWithinAvailableOnly(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 20000), credit("equity_capital", 20000))
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 10000), credit("customer:alice", 10000))
	// Holds arrive in step 1.3; set one by hand so available (7000) differs from posted (10000).
	if _, err := e.db.Owner.Exec(ctxT(t), `update balances set held_minor = 3000 where account_id = (select id from accounts where code = 'customer:alice')`); err != nil {
		t.Fatal(err)
	}
	txBefore, entriesBefore := e.count(t, "transactions"), e.count(t, "entries")

	err := adjust(e, t, "adj-1", debit("customer:alice", 7001), credit("suspense", 7001))
	requireRefusal(t, err, codes.FailedPrecondition, ledgerv1.Reason_REASON_INSUFFICIENT_FUNDS)
	if got := e.posted(t, "customer:alice"); got != 10000 {
		t.Fatalf("alice = %d after a refused adjustment, want 10000", got)
	}
	if e.count(t, "transactions") != txBefore || e.count(t, "entries") != entriesBefore {
		t.Fatal("a refused adjustment wrote rows")
	}
	if got := e.posted(t, "suspense"); got != 0 {
		t.Fatalf("suspense = %d: the refused adjustment's other side was applied", got)
	}

	if err := adjust(e, t, "adj-2", debit("customer:alice", 7000), credit("suspense", 7000)); err != nil {
		t.Fatalf("a debit of exactly the available funds: %v", err)
	}
	if got := e.posted(t, "customer:alice"); got != 3000 {
		t.Fatalf("alice = %d, want 3000", got)
	}
	if err := adjust(e, t, "adj-3", debit("customer:alice", 1), credit("suspense", 1)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("nothing is available any more: got %v", err)
	}
	e.assertTrialBalance(t)
}

func TestAdjustment_ConcurrentDebitsCannotOverspend(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 1000), credit("equity_capital", 1000))
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 1000), credit("customer:alice", 1000))

	const callers = 20 // each debits 100 of the 1,000 available: exactly 10 may pass
	var wg sync.WaitGroup
	var ok, refused atomic.Int32
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := adjust(e, t, fmt.Sprintf("adj-%d", i), debit("customer:alice", 100), credit("suspense", 100))
			switch status.Code(err) {
			case codes.OK:
				ok.Add(1)
			case codes.FailedPrecondition:
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 10 || refused.Load() != 10 {
		t.Fatalf("%d passed and %d refused, want 10 and 10", ok.Load(), refused.Load())
	}
	if got := e.posted(t, "customer:alice"); got != 0 {
		t.Fatalf("alice = %d, want 0", got)
	}
	e.assertTrialBalance(t)
}

func TestAdjustment_ReversesLinksTheCorrection(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	orig := e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
	ref := reference(t, map[string]any{"reason": "wrong amount", "authorized_by": "ops-lead"})
	fix := func(key, reverses string) error {
		_, err := e.client.PostTransaction(ctxT(t), &ledgerv1.PostTransactionRequest{
			IdempotencyKey: key, Type: "adjustment", BusinessDate: "2026-12-04", Reference: ref, Reverses: reverses,
			Entries: []*ledgerv1.Entry{debit("customer:alice", 100), credit("deposit_usdc", 100)},
		})
		return err
	}
	if err := fix("adj-1", orig.Id); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, fix("adj-2", orig.Id), codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	requireRefusal(t, fix("adj-3", "0190aaaa-0000-7000-8000-000000000000"), codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	requireRefusal(t, fix("adj-4", "not-a-uuid"), codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)

	_, err := e.client.PostTransaction(ctxT(t), &ledgerv1.PostTransactionRequest{
		IdempotencyKey: "cap-1", Type: "capital", BusinessDate: "2026-12-04", Reverses: orig.Id,
		Entries: []*ledgerv1.Entry{debit("treasury_usdc", 100), credit("equity_capital", 100)},
	})
	requireRefusal(t, err, codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
}

func TestGetBalance_AccountLookup(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))

	byCode, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "customer:alice"}})
	if err != nil {
		t.Fatal(err)
	}
	b := byCode.Balance
	if b.PostedMinor != 500 || b.HeldMinor != 0 || b.AvailableMinor != 500 || b.Currency != "USD" {
		t.Fatalf("unexpected balance %v", b)
	}
	byID, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: b.AccountId}})
	if err != nil || byID.Balance.AccountCode != "customer:alice" {
		t.Fatalf("by ID: %v, %v", byID, err)
	}

	_, err = e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "customer:nobody"}})
	requireRefusal(t, err, codes.NotFound, ledgerv1.Reason_REASON_ACCOUNT_NOT_FOUND)
	if _, err = e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no account set: got %v", err)
	}
}

func TestUnbuiltRPCsAreUnimplemented(t *testing.T) {
	e := newEnv(t)
	ctx := ctxT(t)
	asOf := &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "suspense"}, AsOf: timestamppb.New(time.Unix(1, 0))}
	calls := map[string]error{}
	_, calls["GetBalance as_of"] = e.client.GetBalance(ctx, asOf)
	_, calls["PlaceHold"] = e.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{})
	_, calls["IncrementHold"] = e.client.IncrementHold(ctx, &ledgerv1.IncrementHoldRequest{})
	_, calls["ReleaseHold"] = e.client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{})
	_, calls["CaptureHold"] = e.client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{})
	_, calls["ExpireHolds"] = e.client.ExpireHolds(ctx, &ledgerv1.ExpireHoldsRequest{})
	_, calls["ListTransactions"] = e.client.ListTransactions(ctx, &ledgerv1.ListTransactionsRequest{})
	_, calls["ListHolds"] = e.client.ListHolds(ctx, &ledgerv1.ListHoldsRequest{})
	_, calls["TrialBalance"] = e.client.TrialBalance(ctx, &ledgerv1.TrialBalanceRequest{})
	for name, err := range calls {
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("%s: got %v, want Unimplemented", name, err)
		}
	}
}

func TestPostTransaction_BalanceOverflowIsRefused(t *testing.T) {
	e := newEnv(t)
	e.mustPost(t, "cap-max", "capital", debit("treasury_usdc", math.MaxInt64), credit("equity_capital", math.MaxInt64))
	txBefore, entriesBefore := e.count(t, "transactions"), e.count(t, "entries")

	_, err := e.post(ctxT(t), "cap-1", "capital", nil, debit("treasury_usdc", 1), credit("equity_capital", 1))
	requireRefusal(t, err, codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING)
	if e.count(t, "transactions") != txBefore || e.count(t, "entries") != entriesBefore {
		t.Fatal("the refused post wrote rows")
	}
	if got := e.posted(t, "treasury_usdc"); got != math.MaxInt64 {
		t.Fatalf("treasury_usdc = %d, want unchanged", got)
	}
}
