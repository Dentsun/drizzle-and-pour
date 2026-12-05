package fund

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

type fakeLedger struct {
	got *ledgerv1.PostTransactionRequest
	err error
}

func (f *fakeLedger) PostTransaction(_ context.Context, in *ledgerv1.PostTransactionRequest, _ ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error) {
	f.got = in
	return &ledgerv1.PostTransactionResponse{Transaction: &ledgerv1.Transaction{Id: "tx-1"}}, f.err
}

func TestCredit_PostsABalancedAdjustmentWithItsAuditFields(t *testing.T) {
	l := &fakeLedger{}
	f := Funder{Ledger: l, Clock: clock.NewFake(time.Date(2026, 12, 5, 23, 59, 0, 0, time.UTC))}
	tx, err := f.Credit(context.Background(), "fund:acct-1:1", "customer:acct-1", 10000)
	if err != nil || tx.GetId() != "tx-1" {
		t.Fatalf("Credit: %v, %v", tx, err)
	}
	in := l.got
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
	if ref["reason"] != Reason || ref["authorized_by"] != AuthorizedBy {
		t.Errorf("reference %v, want the reason and authorized_by an adjustment requires", ref)
	}
}

func TestCredit_RefusesANonPositiveAmountAndWrapsLedgerErrors(t *testing.T) {
	l := &fakeLedger{}
	f := Funder{Ledger: l, Clock: clock.System()}
	for _, amount := range []int64{0, -5} {
		if _, err := f.Credit(context.Background(), "k", "customer:a", amount); err == nil || l.got != nil {
			t.Errorf("amount %d: err %v, ledger called %v; want a refusal before any call", amount, err, l.got != nil)
		}
	}
	l.err = errors.New("boom")
	if _, err := f.Credit(context.Background(), "k", "customer:a", 1); !errors.Is(err, l.err) {
		t.Errorf("ledger error not wrapped: %v", err)
	}
}
