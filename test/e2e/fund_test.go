//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// Funding twice with one key, one after the other and then 20 at once, credits the account once (INV-5).
func TestFund_SameKey_CreditsOnce(t *testing.T) {
	cust := stack.NewCustomer(t)
	key := "e2e:" + uuid.NewString()
	credit := func() (string, error) {
		tx, err := stack.Funder.Credit(context.Background(), key, cust.LedgerKey, 10000, "e2e funding", "e2e harness")
		return tx.GetId(), err
	}
	idempotencytest.Duplicate(t, credit)
	idempotencytest.Concurrent(t, 20, credit)
	wantBalance(t, cust, 10000, 0)
	// A repeat returns the stored posting, which the reversal names.
	funding, err := stack.Funder.Credit(context.Background(), key, cust.LedgerKey, 10000, "e2e funding", "e2e harness")
	if err != nil {
		t.Fatal(err)
	}
	reverseFunding(t, funding, cust.LedgerKey, 10000)
}

// reverseFunding posts the reversing adjustment of an operator funding once its test is done. Operator funding debits
// bank_cash with no bank-sim entry, so left in place it would be a bank_mismatch in every later recon run on the stack.
func reverseFunding(t *testing.T, funding *ledgerv1.Transaction, account string, amountMinor int64) {
	t.Helper()
	ref, err := structpb.NewStruct(map[string]any{"reason": "e2e: undo operator funding, which has no bank entry", "authorized_by": "e2e harness"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stack.Ledger.PostTransaction(context.Background(), &ledgerv1.PostTransactionRequest{
		IdempotencyKey: "e2e-unfund:" + funding.GetId(), Type: "adjustment", BusinessDate: funding.GetBusinessDate(), Reverses: funding.GetId(), Reference: ref,
		Entries: []*ledgerv1.Entry{
			{AccountCode: account, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: amountMinor},
			{AccountCode: "bank_cash", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: amountMinor},
		},
	})
	if err != nil {
		t.Fatalf("reverse funding %s: %v", funding.GetId(), err)
	}
}
