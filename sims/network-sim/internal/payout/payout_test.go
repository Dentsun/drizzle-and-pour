package payout

import (
	"math"
	"testing"
	"time"
)

func TestCompute_Table(t *testing.T) {
	for _, c := range []struct {
		name                           string
		captures, refunds, interchange int64
		fee, payout                    int64
	}{
		{"a capture", 10000, 0, 180, 50, 9770},
		{"fee rounds down below a whole cent", 199, 0, 0, 0, 199},
		{"fee of one cent", 200, 0, 0, 1, 199},
		{"fee still one cent", 399, 0, 0, 1, 398},
		{"only refunds", 0, 3500, -53, 0, -3447},
		{"refund of an earlier day's capture", 1000, 5000, -65, 5, -3940},
		{"payout exactly zero", 200, 0, 199, 1, 0},
		{"the largest capture", 999999999999, 0, 0, 4999999999, 995000000000},
	} {
		got := Compute(c.captures, c.refunds, c.interchange)
		want := Amounts{CapturesMinor: c.captures, RefundsMinor: c.refunds, InterchangeMinor: c.interchange, FeeMinor: c.fee, PayoutMinor: c.payout}
		if got != want {
			t.Errorf("%s: Compute(%d, %d, %d) = %+v, want %+v", c.name, c.captures, c.refunds, c.interchange, got, want)
		}
	}
}

func TestBaseUnits_RefusesAPayoutThatWouldOverflow(t *testing.T) {
	if got, err := baseUnits(9770); err != nil || got != 97_700_000 {
		t.Fatalf("baseUnits(9770) = %d, %v; want 97700000", got, err)
	}
	if got, err := baseUnits(math.MaxInt64 / 10_000); err != nil || got != math.MaxInt64/10_000*10_000 {
		t.Fatalf("the largest payout that fits: %d, %v", got, err)
	}
	if _, err := baseUnits(math.MaxInt64/10_000 + 1); err == nil {
		t.Fatal("a payout beyond int64 base units was accepted")
	}
}

func TestKey_IsMerchantAndDate(t *testing.T) {
	d := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if got := Key("SHOP30000000001", d); got != "payout:SHOP30000000001:2026-12-05" {
		t.Fatalf("Key = %q", got)
	}
}
