package service

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// Text that Postgres refuses (a NUL byte is SQLSTATE 22021, an oversized index key 54000) must be refused up
// front as bad input, not surface as Internal.
var badText = map[string]string{
	"too long":  strings.Repeat("x", maxTextBytes+1),
	"NUL byte":  "a\x00b",
	"NUL first": "\x00",
}

func requireBadInput(t *testing.T, err error) {
	t.Helper()
	if status.Code(err) != codes.InvalidArgument || ReasonOf(err) != commonv1.Reason_REASON_INVALID_POSTING {
		t.Fatalf("got %v (reason %s), want InvalidArgument with INVALID_POSTING", err, ReasonOf(err))
	}
}

func TestCheckText(t *testing.T) {
	if err := checkText("key", strings.Repeat("x", maxTextBytes)); err != nil {
		t.Fatalf("a %d-byte value is allowed: %v", maxTextBytes, err)
	}
	for name, s := range badText {
		t.Run(name, func(t *testing.T) { requireBadInput(t, checkText("key", s)) })
	}
}

func TestValidateHoldRequestsRefuseBadText(t *testing.T) {
	const account = "01990000-0000-7000-8000-000000000001"
	money := &commonv1.Money{AmountMinor: 100, Currency: "USD"}
	for name, s := range badText {
		t.Run(name, func(t *testing.T) {
			for field, req := range map[string]*ledgerv1.PlaceHoldRequest{
				"place key":       {IdempotencyKey: s, AccountId: account, LifecycleId: "L1", Amount: money, ExpiresAt: timestamppb.Now()},
				"place lifecycle": {IdempotencyKey: "k", AccountId: account, LifecycleId: s, Amount: money, ExpiresAt: timestamppb.Now()},
			} {
				_, _, err := validatePlace(req)
				t.Run(field, func(t *testing.T) { requireBadInput(t, err) })
			}
			_, err := validateIncrement(&ledgerv1.IncrementHoldRequest{IdempotencyKey: s, LifecycleId: "L1", Amount: money})
			requireBadInput(t, err)
			_, err = validateIncrement(&ledgerv1.IncrementHoldRequest{IdempotencyKey: "k", LifecycleId: s, Amount: money})
			requireBadInput(t, err)
			requireBadInput(t, validateRelease(&ledgerv1.ReleaseHoldRequest{IdempotencyKey: s, LifecycleId: "L1"}))
			requireBadInput(t, validateRelease(&ledgerv1.ReleaseHoldRequest{IdempotencyKey: "k", LifecycleId: s}))
			requireBadInput(t, validateRelease(&ledgerv1.ReleaseHoldRequest{IdempotencyKey: "k", LifecycleId: "L1", IncrementKey: s}))
		})
	}
}

func TestParsePostRefusesBadText(t *testing.T) {
	entries := func(code string) []*ledgerv1.Entry {
		return []*ledgerv1.Entry{
			{AccountCode: "deposit_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 100},
			{AccountCode: code, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 100},
		}
	}
	for name, s := range badText {
		t.Run(name, func(t *testing.T) {
			_, err := parsePost(&ledgerv1.PostTransactionRequest{IdempotencyKey: s, Type: "deposit_usdc", BusinessDate: "2026-12-04", Entries: entries("customer:alice")})
			requireBadInput(t, err)
			_, err = parsePost(&ledgerv1.PostTransactionRequest{IdempotencyKey: "k", Type: "deposit_usdc", BusinessDate: "2026-12-04", Entries: entries("customer:" + s)})
			requireBadInput(t, err)
		})
	}
}
