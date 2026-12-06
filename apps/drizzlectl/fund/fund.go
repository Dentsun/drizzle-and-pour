// Package fund puts money on a customer account as an operator action: a ledger adjustment posting that names a reason
// and an author (ADR 0056, which amends ADR 0032). No service has a funding endpoint until treasury and bank-sim exist,
// so drizzlectl and the end-to-end harness call this instead. Nothing under services/ may import it.
package fund

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	// source is the system account debited, as if a bank transfer had arrived.
	source = "bank_cash"
	// keyPrefix keeps funding keys apart from every other ledger key.
	keyPrefix = "fund:"
	// maxLedgerKey is the ledger's limit on an idempotency key, in bytes.
	maxLedgerKey = 256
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
// bank_cash account. The posting's idempotency key is "fund:"+key: the same key posts once. The ledger returns the
// stored transaction for a repeat without comparing bodies, so Credit does: a key that already funded a different
// amount or account is an error, not a silent success. reason and authorizedBy go into the posting's reference, so
// every credit has a cause and an author.
func (f Funder) Credit(ctx context.Context, key, accountCode string, amountMinor int64, reason, authorizedBy string) (*ledgerv1.Transaction, error) {
	switch {
	case amountMinor <= 0:
		return nil, errors.New("fund: amountMinor must be positive")
	case key == "" || len(keyPrefix+key) > maxLedgerKey:
		return nil, fmt.Errorf("fund: key must be 1 to %d bytes", maxLedgerKey-len(keyPrefix))
	case strings.TrimSpace(reason) == "" || strings.TrimSpace(authorizedBy) == "":
		return nil, errors.New("fund: reason and authorizedBy are required")
	}
	ref, err := structpb.NewStruct(map[string]any{"reason": reason, "authorized_by": authorizedBy})
	if err != nil {
		return nil, err
	}
	resp, err := f.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: keyPrefix + key,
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
	tx := resp.GetTransaction()
	if !hasEntry(tx, source, ledgerv1.Direction_DIRECTION_DEBIT, amountMinor) || !hasEntry(tx, accountCode, ledgerv1.Direction_DIRECTION_CREDIT, amountMinor) {
		return nil, fmt.Errorf("fund: key %q already posted a different credit; use a new key", key)
	}
	return tx, nil
}

func hasEntry(tx *ledgerv1.Transaction, account string, dir ledgerv1.Direction, amountMinor int64) bool {
	return slices.ContainsFunc(tx.GetEntries(), func(e *ledgerv1.Entry) bool {
		return e.GetAccountCode() == account && e.GetDirection() == dir && e.GetAmountMinor() == amountMinor
	})
}
