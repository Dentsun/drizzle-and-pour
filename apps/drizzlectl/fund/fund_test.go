package fund

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund/fundtest"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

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
	l := &fundtest.Ledger{}
	tx, err := newFunder(l).Credit(context.Background(), "acct-1:1", "customer:acct-1", 10000, "demo funding", "operator")
	if err != nil || tx.GetId() != "tx-fund:acct-1:1" {
		t.Fatalf("Credit: %v, %v", tx, err)
	}
	in := l.Requests()[0]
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
	l := &fundtest.Ledger{}
	idempotencytest.Duplicate(t, credit(newFunder(l), "dup"))
	if n := l.Postings(); n != 1 {
		t.Errorf("%d postings after a repeated key, want 1", n)
	}
}

func TestFund_Concurrent(t *testing.T) {
	l := &fundtest.Ledger{}
	idempotencytest.Concurrent(t, 20, credit(newFunder(l), "race"))
	if n := l.Postings(); n != 1 {
		t.Errorf("%d postings after 20 concurrent calls on one key, want 1", n)
	}
}

func TestFund_RefusesNonPositive(t *testing.T) {
	for _, amount := range []int64{0, -5} {
		l := &fundtest.Ledger{}
		_, err := newFunder(l).Credit(context.Background(), "k", "customer:a", amount, "r", "a")
		if err == nil || len(l.Requests()) != 0 {
			t.Errorf("amount %d: err %v, ledger calls %d; want a refusal before any call", amount, err, len(l.Requests()))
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
		l := &fundtest.Ledger{}
		_, err := newFunder(l).Credit(context.Background(), c.key, "customer:a", 1, c.reason, c.author)
		if err == nil || len(l.Requests()) != 0 {
			t.Errorf("%s: err %v, ledger calls %d; want a refusal before any call", c.name, err, len(l.Requests()))
		}
	}
}

func TestFund_WrapsLedgerErrors(t *testing.T) {
	boom := errors.New("boom")
	_, err := newFunder(&fundtest.Ledger{Err: boom}).Credit(context.Background(), "k", "customer:a", 1, "r", "a")
	if !errors.Is(err, boom) {
		t.Errorf("ledger error not wrapped: %v", err)
	}
}

func TestFund_RefusesAKeyThatAlreadyPostedADifferentCredit(t *testing.T) {
	f := newFunder(&fundtest.Ledger{})
	ctx := context.Background()
	if _, err := f.Credit(ctx, "k", "customer:acct-1", 10000, "r", "a"); err != nil {
		t.Fatalf("first credit: %v", err)
	}
	for _, c := range []struct {
		name, account string
		amount        int64
	}{
		{"another amount", "customer:acct-1", 100000},
		{"another account", "customer:acct-2", 10000},
	} {
		if _, err := f.Credit(ctx, "k", c.account, c.amount, "r", "a"); err == nil || !strings.Contains(err.Error(), "different credit") {
			t.Errorf("%s: err %v, want a refusal naming the key reuse", c.name, err)
		}
	}
	if _, err := f.Credit(ctx, "k", "customer:acct-1", 10000, "r", "a"); err != nil {
		t.Errorf("an identical repeat: %v, want success", err)
	}
}
