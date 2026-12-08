package dayclose

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
)

func TestExceptionType_FromMatchKindAndHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind ledgerv1.MatchKind
		hold *ledgerv1.Hold
		want string
	}{
		{"matched tip", ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{AuthorizedMinor: 450, CapturedMinor: 540, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED}, ""},
		{"matched not final", ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{AuthorizedMinor: 6000, CapturedMinor: 2500, HeldMinor: 3500, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE}, ""},
		{"force post", ledgerv1.MatchKind_MATCH_KIND_FORCE_POST, nil, "force_post"},
		{"late captured", ledgerv1.MatchKind_MATCH_KIND_LATE, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED}, "over_capture"},
		{"late expired", ledgerv1.MatchKind_MATCH_KIND_LATE, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED}, "late_clearing"},
		{"late reversed", ledgerv1.MatchKind_MATCH_KIND_LATE, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_REVERSED}, "late_clearing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := exceptionType(tc.kind, tc.hold); got != tc.want {
				t.Fatalf("exceptionType = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClearingKey_IsFileAndSeq(t *testing.T) {
	if got := clearingKey("0193-file", 7); got != "clr:0193-file:7" {
		t.Fatalf("clearingKey = %q", got)
	}
}

func TestCardNotFound_OnlyThePolicyReason(t *testing.T) {
	withDetail := func(c codes.Code, d protoadapt.MessageV1) error {
		s, err := status.New(c, "refused").WithDetails(d)
		if err != nil {
			t.Fatal(err)
		}
		return s.Err()
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"policy card not found", withDetail(codes.NotFound, &policyv1.PolicyError{Reason: commonv1.Reason_REASON_CARD_NOT_FOUND}), true},
		{"not found without details", status.Error(codes.NotFound, "card not found"), false},
		{"ledger account not found", withDetail(codes.NotFound, &ledgerv1.LedgerError{Reason: commonv1.Reason_REASON_ACCOUNT_NOT_FOUND}), false},
		{"unavailable", status.Error(codes.Unavailable, "down"), false},
		{"plain error", errors.New("card not found"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cardNotFound(tc.err); got != tc.want {
				t.Fatalf("cardNotFound = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRefundEntries_BalanceWithAndWithoutTakeBack(t *testing.T) {
	for _, tc := range []struct {
		name             string
		amount, takeBack int64
		want             []string
	}{
		{"no take-back", 100, 0, []string{"DIRECTION_DEBIT network_payable 100", "DIRECTION_CREDIT customer:a:agent:b 100"}},
		{"part take-back", 100, 2, []string{"DIRECTION_DEBIT network_payable 98", "DIRECTION_DEBIT interchange_revenue 2", "DIRECTION_CREDIT customer:a:agent:b 100"}},
		{"whole take-back", 1, 1, []string{"DIRECTION_DEBIT interchange_revenue 1", "DIRECTION_CREDIT customer:a:agent:b 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			var debits, credits int64
			for _, e := range refundEntries("customer:a:agent:b", tc.amount, tc.takeBack) {
				if e.GetAmountMinor() <= 0 {
					t.Fatalf("entry %v: the ledger refuses an amount that is not positive", e)
				}
				if e.GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT {
					debits += e.GetAmountMinor()
				} else {
					credits += e.GetAmountMinor()
				}
				got = append(got, fmt.Sprintf("%s %s %d", e.GetDirection(), e.GetAccountCode(), e.GetAmountMinor()))
			}
			if debits != credits {
				t.Fatalf("INV-1: debits %d, credits %d", debits, credits)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("entries %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCrashRecord_SetCountOrHalfThePending(t *testing.T) {
	for _, c := range []struct{ after, pending, want int }{
		{0, 6, 3}, {0, 7, 3}, {0, 2, 1}, {0, 1, 1}, {2, 6, 2}, {9, 6, 9},
	} {
		if got := crashRecord(c.after, c.pending); got != c.want {
			t.Errorf("crashRecord(%d, %d) = %d, want %d", c.after, c.pending, got, c.want)
		}
	}
}
