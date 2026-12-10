//go:build integration

package service_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/replay"
)

// lastCommitted is the created_at of the newest transaction: the point in time a later as_of must separate.
func (e *env) lastCommitted(t *testing.T) time.Time {
	t.Helper()
	var at time.Time
	if err := e.db.Owner.QueryRow(ctxT(t), `select max(created_at) from transactions`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func (e *env) trialBalance(t *testing.T, asOf *timestamppb.Timestamp) *ledgerv1.TrialBalanceResponse {
	t.Helper()
	resp, err := e.client.TrialBalance(ctxT(t), &ledgerv1.TrialBalanceRequest{AsOf: asOf})
	if err != nil {
		t.Fatalf("trial balance: %v", err)
	}
	return resp
}

func TestTrialBalance_AsOfIgnoresLaterPostings(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 1000), credit("equity_capital", 1000))
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
	cut := timestamppb.New(e.lastCommitted(t))
	time.Sleep(20 * time.Millisecond)
	e.mustPost(t, "dep-2", "deposit_usdc", debit("deposit_usdc", 300), credit("customer:alice", 300))

	then := e.trialBalance(t, cut)
	if !then.Balanced || then.DebitNormalMinor != 1500 || then.CreditNormalMinor != 1500 {
		t.Fatalf("as of the cut: balanced=%v debit-normal %d credit-normal %d, want 1500 each", then.Balanced, then.DebitNormalMinor, then.CreditNormalMinor)
	}
	alice := accountOf(t, then, "customer:alice")
	if alice.PostedMinor != 500 || alice.HeldMinor != 0 || alice.AvailableMinor != 500 {
		t.Fatalf("alice as of the cut: %v, want posted 500", alice)
	}

	now := e.trialBalance(t, nil)
	if !now.Balanced || now.DebitNormalMinor != 1800 || now.CreditNormalMinor != 1800 {
		t.Fatalf("now: balanced=%v debit-normal %d credit-normal %d, want 1800 each", now.Balanced, now.DebitNormalMinor, now.CreditNormalMinor)
	}
	if got := accountOf(t, now, "customer:alice").PostedMinor; got != 800 {
		t.Fatalf("alice now = %d, want 800", got)
	}

	before := e.trialBalance(t, timestamppb.New(time.Unix(1, 0)))
	if !before.Balanced || before.DebitNormalMinor != 0 || len(before.Accounts) != 0 {
		t.Fatalf("before the ledger existed: %v, want no accounts and zero totals", before)
	}
}

func TestTrialBalance_FutureAsOfIsRefused(t *testing.T) {
	e := newEnv(t)
	_, err := e.client.TrialBalance(ctxT(t), &ledgerv1.TrialBalanceRequest{AsOf: timestamppb.New(time.Now().Add(time.Hour))})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
	_, err = e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{
		Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "suspense"}, AsOf: timestamppb.New(time.Now().Add(time.Hour)),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("GetBalance: got %v, want InvalidArgument", err)
	}
}

func TestTrialBalance_CurrentCarriesHeld(t *testing.T) {
	e := newEnv(t)
	id := e.customer(t, "alice", 1000)
	e.mustPlace(t, "p1", id, "L1", 400)

	alice := accountOf(t, e.trialBalance(t, nil), "customer:alice")
	if alice.PostedMinor != 1000 || alice.HeldMinor != 400 || alice.AvailableMinor != 600 {
		t.Fatalf("alice = %v, want posted 1000 held 400 available 600", alice)
	}
}

func accountOf(t *testing.T, tb *ledgerv1.TrialBalanceResponse, code string) *ledgerv1.Balance {
	t.Helper()
	for _, a := range tb.Accounts {
		if a.AccountCode == code {
			return a
		}
	}
	t.Fatalf("no %s in the trial balance", code)
	return nil
}

func TestGetBalance_AsOfRebuildsPostedFromEntries(t *testing.T) {
	e := newEnv(t)
	id := e.customer(t, "alice", 500)
	cut := timestamppb.New(e.lastCommitted(t))
	time.Sleep(20 * time.Millisecond)
	e.mustPost(t, "dep-2", "deposit_usdc", debit("deposit_usdc", 300), credit("customer:alice", 300))
	e.mustPlace(t, "p1", id, "L1", 200)

	for _, account := range []*ledgerv1.GetBalanceRequest{
		{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "customer:alice"}, AsOf: cut},
		{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: id}, AsOf: cut},
	} {
		resp, err := e.client.GetBalance(ctxT(t), account)
		if err != nil {
			t.Fatal(err)
		}
		b := resp.Balance
		if b.AccountId != id || b.AccountCode != "customer:alice" || b.PostedMinor != 500 || b.HeldMinor != 0 || b.AvailableMinor != 500 {
			t.Fatalf("as of the cut: %v, want posted 500, held 0, available 500", b)
		}
	}
	if b := e.balance(t, "customer:alice"); b.PostedMinor != 800 || b.HeldMinor != 200 {
		t.Fatalf("now: %v, want posted 800 held 200", b)
	}
	_, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{
		Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: "customer:nobody"}, AsOf: cut,
	})
	requireRefusal(t, err, codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND)
}

// drain pages through a list RPC and returns the IDs in the order served.
func drain(t *testing.T, limit int32, page func(limit int32, token string) (ids []string, next string, err error)) []string {
	t.Helper()
	var all []string
	token := ""
	for range 10_000 {
		ids, next, err := page(limit, token)
		if err != nil {
			t.Fatalf("page after %q: %v", token, err)
		}
		all = append(all, ids...)
		if next == "" {
			return all
		}
		token = next
	}
	t.Fatal("paging did not end")
	return nil
}

// requireStablePaging checks the keyset contract: ascending order, no repeat, and every row committed before the
// first page was read is served exactly once, however many rows arrive while paging.
func requireStablePaging(t *testing.T, existing, served []string) {
	t.Helper()
	seen := map[string]bool{}
	for i, id := range served {
		if seen[id] {
			t.Fatalf("%s served twice", id)
		}
		seen[id] = true
		if i > 0 && served[i-1] >= id {
			t.Fatalf("page order broke: %s after %s", id, served[i-1])
		}
	}
	for _, id := range existing {
		if !seen[id] {
			t.Fatalf("%s existed before paging started and was skipped", id)
		}
	}
}

// insertWhile runs insert on several goroutines until stop closes, so rows keep arriving while a test pages.
func insertWhile(stop <-chan struct{}, workers int, insert func(worker, n int)) *sync.WaitGroup {
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
					insert(w, n)
				}
			}
		}()
	}
	return &wg
}

func TestListTransactions_KeysetPagingStable(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	var existing []string
	for i := range 25 {
		existing = append(existing, e.mustPost(t, fmt.Sprintf("seed-%d", i), "deposit_usdc", debit("deposit_usdc", 10), credit("customer:alice", 10)).Id)
	}
	stop := make(chan struct{})
	writers := insertWhile(stop, 3, func(w, n int) {
		_, _ = e.post(context.Background(), fmt.Sprintf("live-%d-%d", w, n), "deposit_usdc", nil, debit("deposit_usdc", 1), credit("customer:alice", 1))
	})

	served := drain(t, 4, func(limit int32, token string) ([]string, string, error) {
		resp, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{Limit: limit, PageToken: token})
		var ids []string
		for _, tx := range resp.GetTransactions() {
			ids = append(ids, tx.Id)
			if len(tx.Entries) != 2 {
				t.Errorf("transaction %s lists %d entries, want 2", tx.Id, len(tx.Entries))
			}
		}
		return ids, resp.GetNextPageToken(), err
	})
	close(stop)
	writers.Wait()
	requireStablePaging(t, existing, served)
}

func TestListTransactions_PageSizeAndToken(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	for i := range 3 {
		e.mustPost(t, fmt.Sprintf("p-%d", i), "deposit_usdc", debit("deposit_usdc", 10), credit("customer:alice", 10))
	}
	first, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{Limit: 3})
	if err != nil || len(first.Transactions) != 3 || first.NextPageToken != "" {
		t.Fatalf("a page that holds everything: %d rows, token %q, %v; want 3 rows and no token", len(first.GetTransactions()), first.GetNextPageToken(), err)
	}
	_, err = e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{PageToken: "not-a-token"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad token: got %v, want InvalidArgument", err)
	}
	_, err = e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{Limit: -1})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative limit: got %v, want InvalidArgument", err)
	}
	all, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{Limit: 100_000})
	if err != nil || len(all.Transactions) != 3 {
		t.Fatalf("a limit above the maximum is clamped, not refused: %v, %v", all, err)
	}
}

func TestListHolds_KeysetPagingStable(t *testing.T) {
	e := newEnv(t)
	id := e.customer(t, "alice", 1_000_000)
	var existing []string
	for i := range 15 {
		existing = append(existing, e.mustPlace(t, fmt.Sprintf("seed-%d", i), id, fmt.Sprintf("seed-L%d", i), 10).Id)
	}
	stop := make(chan struct{})
	writers := insertWhile(stop, 3, func(w, n int) {
		_, _ = e.place(context.Background(), fmt.Sprintf("live-%d-%d", w, n), id, fmt.Sprintf("live-L%d-%d", w, n), 1)
	})

	served := drain(t, 4, func(limit int32, token string) ([]string, string, error) {
		resp, err := e.client.ListHolds(ctxT(t), &ledgerv1.ListHoldsRequest{Limit: limit, PageToken: token})
		var ids []string
		for _, h := range resp.GetHolds() {
			ids = append(ids, h.Id)
		}
		return ids, resp.GetNextPageToken(), err
	})
	close(stop)
	writers.Wait()
	requireStablePaging(t, existing, served)
}

// created_at is a transaction's start time, so a posting can start before the transaction that created its account
// and still commit after it. An as_of between the two must not drop that account from the list while counting its entries.
func TestTrialBalance_AsOfListsAnAccountPostedToBeforeItsCreatedAt(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
	var depositAt time.Time
	if err := e.db.Owner.QueryRow(ctxT(t), `select created_at from transactions where idempotency_key = 'dep-1'`).Scan(&depositAt); err != nil {
		t.Fatal(err)
	}
	_, err := e.db.Owner.Exec(ctxT(t), `update accounts set created_at = $1 where code = 'customer:alice'`, depositAt.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	tb := e.trialBalance(t, timestamppb.New(depositAt))
	if !tb.Balanced || tb.DebitNormalMinor != 500 || tb.CreditNormalMinor != 500 {
		t.Fatalf("balanced=%v debit-normal %d credit-normal %d, want 500 each", tb.Balanced, tb.DebitNormalMinor, tb.CreditNormalMinor)
	}
	if got := accountOf(t, tb, "customer:alice").PostedMinor; got != 500 {
		t.Fatalf("alice = %d, want 500", got)
	}
}

// A missing balances row is corruption that replay.Check names; a trial balance must not paper over it with a zero.
func TestTrialBalance_SkipsAnAccountWithNoBalanceRowAndReplayFlagsIt(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	if _, err := e.db.Owner.Exec(ctxT(t), `delete from balances where account_id = (select id from accounts where code = 'customer:alice')`); err != nil {
		t.Fatal(err)
	}
	for _, a := range e.trialBalance(t, nil).Accounts {
		if a.AccountCode == "customer:alice" {
			t.Fatal("the trial balance listed an account with no balances row")
		}
	}
	r, err := replay.Check(ctxT(t), e.db.App)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Mismatches) != 1 || r.Mismatches[0].Check != replay.MissingBalance {
		t.Fatalf("replay reported %v, want one %s", r.Mismatches, replay.MissingBalance)
	}
}

func ids(txs []*ledgerv1.Transaction) []string {
	var out []string
	for _, tx := range txs {
		out = append(out, tx.Id)
	}
	return out
}

func TestListTransactions_ByAccount_OnlyThatAccountsTransactions(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100)
	e.customer(t, "bob", 200)
	mine := e.mustPost(t, "alice-2", "deposit_usdc", debit("deposit_usdc", 5), credit("customer:alice", 5))

	resp, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: alice})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(resp.Transactions); got != 2 {
		t.Fatalf("alice has %d transactions, want 2 (her funding and %s)", got, mine.Id)
	}
	for _, tx := range resp.Transactions {
		if tx.Entries[0].AccountCode != "customer:alice" && tx.Entries[1].AccountCode != "customer:alice" {
			t.Errorf("transaction %s has no entry on alice", tx.Id)
		}
	}
	_, err = e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: "not-a-uuid"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad account_id: got %v, want InvalidArgument", err)
	}
}

func TestListTransactions_NewestFirst_PagesDescendingWithoutGaps(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100)
	for i := range 6 {
		e.mustPost(t, fmt.Sprintf("n-%d", i), "deposit_usdc", debit("deposit_usdc", 1), credit("customer:alice", 1))
	}
	oldestFirst, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: alice})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := len(oldestFirst.Transactions) - 1; i >= 0; i-- {
		want = append(want, oldestFirst.Transactions[i].Id)
	}

	var got []string
	token := ""
	for range 10 {
		page, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: alice, NewestFirst: true, Limit: 3, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids(page.Transactions)...)
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("newest-first pages = %v, want %v", got, want)
	}
}

func TestListHolds_ByLifecycle_OneHoldOrNoneAndRefusesOtherFilters(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "h1", alice, "L1", 10)
	e.mustPlace(t, "h2", alice, "L2", 20)

	got, err := e.client.ListHolds(ctxT(t), &ledgerv1.ListHoldsRequest{LifecycleId: "L2"})
	if err != nil || len(got.Holds) != 1 || got.Holds[0].LifecycleId != "L2" || got.NextPageToken != "" {
		t.Fatalf("hold of L2 = %v, %v; want exactly that hold and no next page", got, err)
	}
	none, err := e.client.ListHolds(ctxT(t), &ledgerv1.ListHoldsRequest{LifecycleId: "L9"})
	if err != nil || len(none.Holds) != 0 {
		t.Fatalf("hold of an unknown lifecycle = %v, %v; want an empty list", none, err)
	}
	for name, req := range map[string]*ledgerv1.ListHoldsRequest{
		"account":    {LifecycleId: "L2", AccountId: alice},
		"status":     {LifecycleId: "L2", Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE},
		"page token": {LifecycleId: "L2", PageToken: "x"},
	} {
		if _, err := e.client.ListHolds(ctxT(t), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("lifecycle with %s: %v, want InvalidArgument", name, err)
		}
	}
}

func TestListHolds_ByAccountAndStatus(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	bob := e.customer(t, "bob", 1000)
	first := e.mustPlace(t, "h1", alice, "L1", 10)
	e.mustPlace(t, "h2", alice, "L2", 20)
	e.mustPlace(t, "h3", bob, "L3", 30)
	e.mustRelease(t, "r1", "L1", 0, "")

	list := func(req *ledgerv1.ListHoldsRequest) []*ledgerv1.Hold {
		t.Helper()
		resp, err := e.client.ListHolds(ctxT(t), req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.Holds
	}
	if got := list(&ledgerv1.ListHoldsRequest{AccountId: alice}); len(got) != 2 {
		t.Fatalf("alice's holds: %d, want 2", len(got))
	}
	active := list(&ledgerv1.ListHoldsRequest{AccountId: alice, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE})
	if len(active) != 1 || active[0].LifecycleId != "L2" {
		t.Fatalf("alice's active holds = %v, want only L2", active)
	}
	newest := list(&ledgerv1.ListHoldsRequest{AccountId: alice, NewestFirst: true})
	if len(newest) != 2 || newest[1].Id != first.Id {
		t.Fatalf("newest first = %v, want L2 then %s", newest, first.Id)
	}
	page := list(&ledgerv1.ListHoldsRequest{AccountId: alice, NewestFirst: true, PageToken: newest[0].Id})
	if len(page) != 1 || page[0].Id != first.Id {
		t.Fatalf("page after the newest = %v, want only %s", page, first.Id)
	}
}

func TestListTransactions_ByAccount_PagesBothOrdersAmongOthersTraffic(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100)
	e.customer(t, "bob", 100)
	for i := range 9 {
		key := fmt.Sprint(i)
		e.mustPost(t, "bob-"+key, "deposit_usdc", debit("deposit_usdc", 1), credit("customer:bob", 1))
		if i%3 == 0 { // two entries on alice in one transaction must list it once
			e.mustPost(t, "alice-"+key, "deposit_usdc", debit("deposit_usdc", 3), credit("customer:alice", 1), credit("customer:alice", 2))
		} else {
			e.mustPost(t, "alice-"+key, "deposit_usdc", debit("deposit_usdc", 1), credit("customer:alice", 1))
		}
		e.mustPost(t, "bob2-"+key, "deposit_usdc", debit("deposit_usdc", 1), credit("customer:bob", 1))
	}
	ascending, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: alice})
	if err != nil {
		t.Fatal(err)
	}
	want := ids(ascending.Transactions)
	if len(want) != 10 {
		t.Fatalf("alice has %d transactions, want 10", len(want))
	}
	for _, newestFirst := range []bool{false, true} {
		expected := want
		if newestFirst {
			expected = nil
			for i := len(want) - 1; i >= 0; i-- {
				expected = append(expected, want[i])
			}
		}
		got := drain(t, 3, func(limit int32, token string) ([]string, string, error) {
			page, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{AccountId: alice, NewestFirst: newestFirst, Limit: limit, PageToken: token})
			if err != nil {
				return nil, "", err
			}
			return ids(page.Transactions), page.NextPageToken, nil
		})
		if fmt.Sprint(got) != fmt.Sprint(expected) {
			t.Errorf("newestFirst=%v: pages = %v, want %v", newestFirst, got, expected)
		}
	}
}

func TestListTransactions_DateRangeIsInclusiveByBusinessDate(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100) // her funding is on 2026-12-04
	e.customer(t, "bob", 100)
	postOn := func(date, key, customer string) string {
		t.Helper()
		resp, err := e.client.PostTransaction(ctxT(t), &ledgerv1.PostTransactionRequest{
			IdempotencyKey: key, Type: "deposit_usdc", BusinessDate: date,
			Entries: []*ledgerv1.Entry{debit("deposit_usdc", 1), credit("customer:"+customer, 1)},
		})
		if err != nil {
			t.Fatalf("post %s: %v", key, err)
		}
		return resp.Transaction.Id
	}
	// Business dates are the caller's, so they do not follow the order the rows were posted in.
	d3 := postOn("2026-12-03", "alice-d3", "alice")
	d5 := postOn("2026-12-05", "alice-d5", "alice")
	d1 := postOn("2026-12-01", "alice-d1", "alice")
	d4 := postOn("2026-12-04", "alice-d4", "alice")
	postOn("2026-12-03", "bob-d3", "bob")
	// uuidv7 orders by millisecond, so the order served is the reference, not the order posted.
	posting := ids(mustList(t, e, &ledgerv1.ListTransactionsRequest{AccountId: alice}).Transactions)
	fund := posting[0]

	cases := []struct {
		name     string
		from, to string
		want     []string // alice's, oldest first
	}{
		{"one day, from and to equal", "2026-12-03", "2026-12-03", []string{d3}},
		{"both ends are included", "2026-12-03", "2026-12-04", []string{fund, d3, d4}},
		{"from only", "2026-12-04", "", []string{fund, d5, d4}},
		{"to only", "", "2026-12-03", []string{d3, d1}},
		{"no rows in the range", "2026-12-06", "2026-12-09", nil},
	}
	byPosting := func(got []string, allowed ...string) []string { // order by posting, not date
		var out []string
		for _, id := range allowed {
			if slices.Contains(got, id) {
				out = append(out, id)
			}
		}
		return out
	}
	for _, c := range cases {
		for _, newestFirst := range []bool{false, true} {
			want := byPosting(c.want, posting...)
			if newestFirst {
				slices.Reverse(want)
			}
			got := drain(t, 2, func(limit int32, token string) ([]string, string, error) {
				page, err := e.client.ListTransactions(ctxT(t), &ledgerv1.ListTransactionsRequest{
					AccountId: alice, NewestFirst: newestFirst, Limit: limit, PageToken: token, From: c.from, To: c.to,
				})
				if err != nil {
					return nil, "", err
				}
				return ids(page.Transactions), page.NextPageToken, nil
			})
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s (newest first %v): got %v, want %v", c.name, newestFirst, got, want)
			}
		}
	}

	// Without an account the range covers every account: both customers' postings of the 3rd.
	all := mustList(t, e, &ledgerv1.ListTransactionsRequest{From: "2026-12-03", To: "2026-12-03"})
	if len(all.Transactions) != 2 {
		t.Errorf("all accounts on the 3rd: %d transactions, want 2 (alice's and bob's)", len(all.Transactions))
	}
	for _, tx := range all.Transactions {
		if tx.BusinessDate != "2026-12-03" {
			t.Errorf("%s is dated %s, outside the range", tx.Id, tx.BusinessDate)
		}
	}

	for name, req := range map[string]*ledgerv1.ListTransactionsRequest{
		"from after to":     {From: "2026-12-05", To: "2026-12-01"},
		"from not a date":   {From: "05/12/2026"},
		"to not a date":     {To: "yesterday"},
		"from with a time":  {From: "2026-12-05T00:00:00Z"},
		"account and a bad": {AccountId: alice, From: "2026-13-01"},
	} {
		if _, err := e.client.ListTransactions(ctxT(t), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", name, err)
		}
	}
}

func mustList(t *testing.T, e *env, req *ledgerv1.ListTransactionsRequest) *ledgerv1.ListTransactionsResponse {
	t.Helper()
	resp, err := e.client.ListTransactions(ctxT(t), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
