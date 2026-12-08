package service

import (
	"regexp"
	"testing"
	"time"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
)

func TestHoldLife_ByMCC(t *testing.T) {
	week, month := 7*24*time.Hour, 30*24*time.Hour
	for _, tc := range []struct {
		mcc  string
		want time.Duration
	}{
		{"5814", week}, {"0000", week}, {"abcd", week}, {"", week},
		{"7011", month}, {"3500", week}, {"3501", month}, {"3999", month}, {"4000", week},
		{"3350", week}, {"3351", month}, {"3441", month}, {"3442", week}, {"7512", month}, {"7513", week},
	} {
		if got := holdLife(tc.mcc); got != tc.want {
			t.Errorf("holdLife(%q) = %v, want %v", tc.mcc, got, tc.want)
		}
	}
}

func TestAuthType_FromDE48(t *testing.T) {
	for _, tc := range []struct {
		de48 string
		want string
		ok   bool
	}{
		{"", kindAuth, true}, {"FIN", kindAuth, true}, {"EST", kindAuth, true}, {"INC", kindIncrement, true},
		{"fin", "", false}, {"PRE", "", false}, {"INCX", "", false},
	} {
		got, ok := authKind(tc.de48)
		if got != tc.want || ok != tc.ok {
			t.Errorf("authKind(%q) = %q, %v; want %q, %v", tc.de48, got, ok, tc.want, tc.ok)
		}
	}
}

func TestDeclineCode_PerReason(t *testing.T) {
	for reason, want := range map[commonv1.Reason]string{
		commonv1.Reason_REASON_CARD_NOT_FOUND:         "14",
		commonv1.Reason_REASON_CARD_INACTIVE:          "62",
		commonv1.Reason_REASON_CARD_EXPIRED:           "54",
		commonv1.Reason_REASON_SPENDER_EXPIRED:        "54",
		commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED: "12",
		commonv1.Reason_REASON_MCC_BLOCKED:            "57",
		commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED:   "57",
		commonv1.Reason_REASON_LIMIT_EXCEEDED:         "61",
		commonv1.Reason_REASON_LIFECYCLE_REVERSED:     "05",
		commonv1.Reason_REASON_UNSPECIFIED:            "96",
		commonv1.Reason_REASON_INSUFFICIENT_FUNDS:     "96",
	} {
		if got := declineCode(reason); got != want {
			t.Errorf("declineCode(%v) = %s, want %s", reason, got, want)
		}
	}
}

func TestLedgerRefusalCode_PerReason(t *testing.T) {
	for reason, want := range map[commonv1.Reason]string{
		commonv1.Reason_REASON_INSUFFICIENT_FUNDS: "51",
		commonv1.Reason_REASON_LIFECYCLE_REVERSED: "05",
		commonv1.Reason_REASON_HOLD_NOT_FOUND:     "05",
		commonv1.Reason_REASON_HOLD_NOT_ACTIVE:    "05",
		commonv1.Reason_REASON_ACCOUNT_NOT_FOUND:  "96",
		commonv1.Reason_REASON_INVALID_POSTING:    "96",
		commonv1.Reason_REASON_UNBALANCED:         "96",
	} {
		if got := ledgerRefusalCode(reason); got != want {
			t.Errorf("ledgerRefusalCode(%v) = %s, want %s", reason, got, want)
		}
	}
}

func TestApprovalCode_Shape(t *testing.T) {
	shape := regexp.MustCompile(`^[A-Z0-9]{6}$`)
	seen := map[string]bool{}
	for range 200 {
		c := newApprovalCode()
		if !shape.MatchString(c) {
			t.Fatalf("approval code %q is not 6 characters of [A-Z0-9]", c)
		}
		seen[c] = true
	}
	if len(seen) < 190 {
		t.Fatalf("only %d distinct codes in 200 draws", len(seen))
	}
}

func TestReleaseAmount_PartialFullAndNoop(t *testing.T) {
	for _, tc := range []struct {
		name        string
		total       int64
		newTotal    int64
		hasNewTotal bool
		want        releasePlan
	}{
		{"no DE95 is a full release", 5000, 0, false, releasePlan{call: true, ledgerAmount: 0, released: 5000}},
		{"new total 0 is a full release", 5000, 0, true, releasePlan{call: true, ledgerAmount: 0, released: 5000}},
		{"full release of nothing still calls the ledger", 0, 0, false, releasePlan{call: true, ledgerAmount: 0, released: 0}},
		{"partial releases the difference", 5000, 3000, true, releasePlan{call: true, ledgerAmount: 2000, released: 2000}},
		{"new total equal to the total releases nothing", 5000, 5000, true, releasePlan{}},
		{"new total above the total releases nothing", 3000, 5000, true, releasePlan{}},
		{"partial against an empty lifecycle releases nothing", 0, 100, true, releasePlan{}},
	} {
		if got := planRelease(tc.total, tc.newTotal, tc.hasNewTotal); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
