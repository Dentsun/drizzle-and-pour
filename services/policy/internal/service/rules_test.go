package service

import (
	"testing"
	"time"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func str(s string) *string { return &s }

// good is a request and a spender that pass rules 1 to 8.
func good() (input, *db.Spender) {
	return input{amount: 500, currency: "USD", mcc: "5411", expiry: "2912", merchantID: "M1"},
		&db.Spender{Status: "active", Expiry: str("2912"), PerTxnLimitMinor: 1000, DailyLimitMinor: 5000,
			BlockedMccs: []string{"7995"}, AllowedMerchants: []string{"M1"}}
}

// breakers make each rule fail on top of whatever else is already broken; the unknown-card rule is handled by the test.
var breakers = map[string]func(*input, *db.Spender){
	ruleSpenderActive:     func(_ *input, s *db.Spender) { s.Status = "frozen" },
	ruleCardNotExpired:    func(in *input, _ *db.Spender) { in.expiry = "2511" },
	ruleSpenderNotExpired: func(_ *input, s *db.Spender) { past := now.Add(-time.Hour); s.ExpiresAt = &past },
	ruleCurrencyUSD:       func(in *input, _ *db.Spender) { in.currency = "EUR" },
	ruleCategoryAllowed:   func(in *input, _ *db.Spender) { in.mcc = "7995" },
	ruleMerchantAllowed:   func(in *input, _ *db.Spender) { in.merchantID = "OTHER" },
	rulePerTransaction:    func(in *input, _ *db.Spender) { in.amount = 1001 },
}

func TestEvaluate_AllPass(t *testing.T) {
	in, s := good()
	got := evaluate(in, s, now)
	if len(got) != len(checks) {
		t.Fatalf("%d results, want one per rule (%d)", len(got), len(checks))
	}
	for _, r := range got {
		if !r.passed || r.reason != commonv1.Reason_REASON_UNSPECIFIED {
			t.Fatalf("rule %s = %+v, want a pass", r.rule, r)
		}
	}
}

func TestEvaluate_FirstFailureWins(t *testing.T) {
	order := make([]string, len(checks))
	for i, c := range checks {
		order[i] = c.rule
	}
	for i := range order {
		for j := i + 1; j < len(order); j++ {
			t.Run(order[i]+"_before_"+order[j], func(t *testing.T) {
				in, s := good()
				for _, name := range []string{order[j], order[i]} {
					if name == ruleCardKnown {
						s = nil
					} else {
						breakers[name](&in, s)
					}
				}
				got := evaluate(in, s, now)
				last := got[len(got)-1]
				if last.rule != order[i] || last.passed || last.reason != checks[i].reason {
					t.Fatalf("last result = %+v, want %s failed with %s", last, order[i], checks[i].reason)
				}
				if len(got) != i+1 {
					t.Fatalf("%d results, want %d: rules after the first failure must not run", len(got), i+1)
				}
			})
		}
	}
}

func TestCardExpiry_ValidThroughEndOfMonth(t *testing.T) {
	in, s := good()
	in.expiry, s.Expiry = "2612", str("2612")
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 31, 23, 59, 59, 999_999_999, time.UTC), true},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), true},
	} {
		got := evaluate(in, s, tc.at)
		if passed := got[len(got)-1].passed; passed != tc.want {
			t.Errorf("at %s: approved %v, want %v", tc.at, passed, tc.want)
		}
	}
}

func TestCardExpiry_RequestMustMatchTheCard(t *testing.T) {
	in, s := good()
	in.expiry = "3012"
	if got := evaluate(in, s, now); got[len(got)-1].rule != ruleCardNotExpired {
		t.Fatalf("a request expiry that differs from the card's must fail card_not_expired, got %+v", got[len(got)-1])
	}
	s.Expiry = nil
	in.expiry = "2912"
	if got := evaluate(in, s, now); got[len(got)-1].rule != ruleCardNotExpired {
		t.Fatalf("a spender with no expiry must fail card_not_expired, got %+v", got[len(got)-1])
	}
}

func TestSpenderExpiry_DeclinesAtTheInstant(t *testing.T) {
	in, s := good()
	at := now
	s.ExpiresAt = &at
	if got := evaluate(in, s, now); got[len(got)-1].rule != ruleSpenderNotExpired || got[len(got)-1].passed {
		t.Fatalf("at the expiry instant: %+v, want spender_not_expired failed", got[len(got)-1])
	}
	if got := evaluate(in, s, now.Add(-time.Nanosecond)); !got[len(got)-1].passed {
		t.Fatalf("a nanosecond before the instant: %+v, want a pass", got[len(got)-1])
	}
}

func TestMerchantList_ComparesTrimmed(t *testing.T) {
	for _, tc := range []struct {
		name, request string
		list          []string
		want          bool
	}{
		{"padded request matches", "  M1 ", []string{"M1"}, true},
		{"case differs", "m1", []string{"M1"}, false},
		{"not listed", "M2", []string{"M1"}, false},
		{"empty request against a list", "   ", []string{"M1"}, false},
		{"no list allows anything", "ANY", nil, true},
		{"no list allows empty", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, s := good()
			in.merchantID, s.AllowedMerchants = tc.request, tc.list
			got := evaluate(in, s, now)
			if passed := got[len(got)-1].passed; passed != tc.want {
				t.Fatalf("approved = %v, want %v (%+v)", passed, tc.want, got[len(got)-1])
			}
		})
	}
}
