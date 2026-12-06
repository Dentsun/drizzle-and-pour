// Package fund puts money on a customer account for tests, through the ledger's adjustment posting (ADR 0032). No
// service has a funding endpoint until treasury and bank-sim exist, so a test or a demo script calls this instead.
// It is test code: nothing under services/ may import it.
package fund

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	// Reason and AuthorizedBy fill the two reference fields an adjustment must carry.
	Reason       = "test funding"
	AuthorizedBy = "test harness"
	// source is the system account debited, as if a bank transfer had arrived.
	source = "bank_cash"
)

// Ledger is the part of the ledger client Credit needs.
type Ledger interface {
	PostTransaction(ctx context.Context, in *ledgerv1.PostTransactionRequest, opts ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error)
}

// Funder credits accounts.
type Funder struct {
	Ledger Ledger
	Clock  clock.Clock
}

// Credit adds amountMinor USD to the ledger account accountCode (customer:<accounts-api account id>), debiting the
// bank_cash account. key is the posting's idempotency key: the same key and request post once.
func (f Funder) Credit(ctx context.Context, key, accountCode string, amountMinor int64) (*ledgerv1.Transaction, error) {
	if amountMinor <= 0 {
		return nil, errors.New("fund: amountMinor must be positive")
	}
	ref, err := structpb.NewStruct(map[string]any{"reason": Reason, "authorized_by": AuthorizedBy})
	if err != nil {
		return nil, err
	}
	resp, err := f.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key,
		Type:           "adjustment",
		BusinessDate:   f.Clock.Now().Format("2006-01-02"),
		Entries: []*ledgerv1.Entry{
			{AccountCode: source, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: amountMinor},
			{AccountCode: accountCode, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: amountMinor},
		},
		Reference: ref,
	})
	if err != nil {
		return nil, fmt.Errorf("fund %s: %w", accountCode, err)
	}
	return resp.GetTransaction(), nil
}
