package fund

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// fakeLedger follows the ledger's rule for PostTransaction: the first request for a key posts and stores the
// transaction, and any later request with that key gets the stored one back, whatever its body says.
type fakeLedger struct {
	mu       sync.Mutex
	byKey    map[string]*ledgerv1.Transaction
	requests []*ledgerv1.PostTransactionRequest
	err      error
}

func (f *fakeLedger) PostTransaction(_ context.Context, in *ledgerv1.PostTransactionRequest, _ ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, in)
	if f.err != nil {
		return nil, f.err
	}
	if f.byKey == nil {
		f.byKey = map[string]*ledgerv1.Transaction{}
	}
	tx, ok := f.byKey[in.GetIdempotencyKey()]
	if !ok {
		tx = &ledgerv1.Transaction{Id: "tx-" + in.GetIdempotencyKey(), IdempotencyKey: in.GetIdempotencyKey()}
		f.byKey[in.GetIdempotencyKey()] = tx
	}
	return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
}

func (f *fakeLedger) postings() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.byKey)
}

func newFunder(l Ledger) Funder {
	return Funder{Ledger: l, Clock: clock.NewFake(time.Date(2026, 12, 5, 23, 59, 0, 0, time.UTC))}
}

func credit(f Funder, key string) func() (string, error) {
	return func() (string, error) {
		tx, err := f.Credit(context.Background(), key, "customer:acct-1", 10000, "demo funding", "operator")
		return tx.GetId(), err
	}
}

func TestFund_PostsABalancedAdjustmentWithItsAuditFields(t *testing.T) {
	l := &fakeLedger{}
	tx, err := newFunder(l).Credit(context.Background(), "acct-1:1", "customer:acct-1", 10000, "demo funding", "operator")
	if err != nil || tx.GetId() != "tx-fund:acct-1:1" {
		t.Fatalf("Credit: %v, %v", tx, err)
	}
	in := l.requests[0]
	if in.GetType() != "adjustment" || in.GetIdempotencyKey() != "fund:acct-1:1" || in.GetBusinessDate() != "2026-12-05" {
		t.Errorf("request %v, want an adjustment keyed fund:acct-1:1 on 2026-12-05", in)
	}
	e := in.GetEntries()
	if len(e) != 2 ||
		e[0].GetAccountCode() != "bank_cash" || e[0].GetDirection() != ledgerv1.Direction_DIRECTION_DEBIT || e[0].GetAmountMinor() != 10000 ||
		e[1].GetAccountCode() != "customer:acct-1" || e[1].GetDirection() != ledgerv1.Direction_DIRECTION_CREDIT || e[1].GetAmountMinor() != 10000 {
		t.Errorf("entries %v, want bank_cash debited and the customer credited by 10000", e)
	}
	ref := in.GetReference().AsMap()
	if ref["reason"] != "demo funding" || ref["authorized_by"] != "operator" {
		t.Errorf("reference %v, want the reason and author the call gave", ref)
	}
}

func TestFund_Duplicate(t *testing.T) {
	l := &fakeLedger{}
	idempotencytest.Duplicate(t, credit(newFunder(l), "dup"))
	if n := l.postings(); n != 1 {
		t.Errorf("%d postings after a repeated key, want 1", n)
	}
}

func TestFund_Concurrent(t *testing.T) {
	l := &fakeLedger{}
	idempotencytest.Concurrent(t, 20, credit(newFunder(l), "race"))
	if n := l.postings(); n != 1 {
		t.Errorf("%d postings after 20 concurrent calls on one key, want 1", n)
	}
}

func TestFund_RefusesNonPositive(t *testing.T) {
	for _, amount := range []int64{0, -5} {
		l := &fakeLedger{}
		_, err := newFunder(l).Credit(context.Background(), "k", "customer:a", amount, "r", "a")
		if err == nil || len(l.requests) != 0 {
			t.Errorf("amount %d: err %v, ledger calls %d; want a refusal before any call", amount, err, len(l.requests))
		}
	}
}

func TestFund_RefusesMissingKeyReasonOrAuthor(t *testing.T) {
	long := strings.Repeat("k", 252) // with the fund: prefix it is over the ledger's 256-byte limit
	for _, c := range []struct{ name, key, reason, author string }{
		{"empty key", "", "r", "a"},
		{"overlong key", long, "r", "a"},
		{"blank reason", "k", " ", "a"},
		{"blank author", "k", "r", ""},
	} {
		l := &fakeLedger{}
		_, err := newFunder(l).Credit(context.Background(), c.key, "customer:a", 1, c.reason, c.author)
		if err == nil || len(l.requests) != 0 {
			t.Errorf("%s: err %v, ledger calls %d; want a refusal before any call", c.name, err, len(l.requests))
		}
	}
}

func TestFund_WrapsLedgerErrors(t *testing.T) {
	boom := errors.New("boom")
	_, err := newFunder(&fakeLedger{err: boom}).Credit(context.Background(), "k", "customer:a", 1, "r", "a")
	if !errors.Is(err, boom) {
		t.Errorf("ledger error not wrapped: %v", err)
	}
}
