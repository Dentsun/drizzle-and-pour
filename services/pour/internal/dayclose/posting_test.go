package dayclose

import (
	"errors"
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

func TestRefundEntries_DebitNetworkPayableCreditCustomer(t *testing.T) {
	got := refundEntries("customer:a:agent:b", 540)
	if len(got) != 2 {
		t.Fatalf("%d entries, want 2", len(got))
	}
	d, c := got[0], got[1]
	if d.GetAccountCode() != "network_payable" || d.GetDirection() != ledgerv1.Direction_DIRECTION_DEBIT || d.GetAmountMinor() != 540 {
		t.Fatalf("debit = %v, want network_payable 540", d)
	}
	if c.GetAccountCode() != "customer:a:agent:b" || c.GetDirection() != ledgerv1.Direction_DIRECTION_CREDIT || c.GetAmountMinor() != 540 {
		t.Fatalf("credit = %v, want customer:a:agent:b 540", c)
	}
}
