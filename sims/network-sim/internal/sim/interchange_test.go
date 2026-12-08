package sim

import (
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	mainCard  = "9999420000000012"
	agentCard = "9999430000000011"
)

func TestRules_TierOrder(t *testing.T) {
	for _, tc := range []struct {
		name           string
		amount         int64
		mcc, entryMode string
		agent          bool
		want           int64
	}{
		{"an agent card under $15 takes the agent rate", 1000, "5411", entryModeTap, true, 35},                      // 25.0 + 10
		{"an agent card at a fuel pump online takes the agent rate", 10_000, "5541", entryModeOnline, true, 260},    // 250 + 10, no fuel cap
		{"a grocery purchase under $15 takes the small-ticket rate", 1000, "5411", entryModeTap, false, 20},         // 15.5 up to 16, + 4
		{"a grocery purchase over $15 takes the grocery rate online too", 2000, "5411", entryModeOnline, false, 31}, // 21.0 + 10
		{"another category over $15 falls to presence", 2000, "5999", entryModeTap, false, 38},                      // 23.0 + 15
	} {
		if got := rules(tc.amount, tc.mcc, tc.entryMode, tc.agent); got != tc.want {
			t.Errorf("%s: rules(%d, %s, %s, %v) = %d, want %d", tc.name, tc.amount, tc.mcc, tc.entryMode, tc.agent, got, tc.want)
		}
	}
}

func TestRules_SmallTicketBoundary(t *testing.T) {
	if got := rules(1500, "5999", entryModeTap, false); got != 27 { // small ticket: 23.25 down to 23, + 4
		t.Errorf("1500 = %d, want 27 (small ticket)", got)
	}
	if got := rules(1501, "5999", entryModeTap, false); got != 32 { // card present: 17.26 down to 17, + 15
		t.Errorf("1501 = %d, want 32 (card present, other)", got)
	}
}

func TestRules_CategoryMCCs(t *testing.T) {
	for _, tc := range []struct {
		mcc  string
		want int64
	}{
		{"5411", 115}, // 1.05% of $100 + 10
		{"5812", 129}, // 1.19% + 10
		{"5814", 129},
		{"5541", 110}, // 1.15% + 25 = 140, capped at 110
		{"5542", 110},
	} {
		for _, mode := range []string{entryModeTap, entryModeOnline} {
			if got := rules(10_000, tc.mcc, mode, false); got != tc.want {
				t.Errorf("$100 at %s (%s) = %d, want %d", tc.mcc, mode, got, tc.want)
			}
		}
	}
	if got := rules(10_000, "5999", entryModeTap, false); got != 130 {
		t.Errorf("$100 at 5999 card present = %d, want 130 (card present, other)", got)
	}
	if got := rules(10_000, "5999", entryModeOnline, false); got != 180 {
		t.Errorf("$100 at 5999 online = %d, want 180 (online, other)", got)
	}
}

func TestRules_FuelCapAppliesToTotal(t *testing.T) {
	if got := rules(10_000, "5541", entryModeTap, false); got != 110 {
		t.Errorf("$100 of fuel = %d, want 110", got)
	}
	if got := rules(5000, "5542", entryModeTap, false); got != 83 { // 57.5 up to 58, + 25: under the cap
		t.Errorf("$50 of fuel = %d, want 83", got)
	}
}

func TestRules_HalfUpToTheCent(t *testing.T) {
	for _, tc := range []struct {
		amount         int64
		mcc, entryMode string
		agent          bool
		want           int64
	}{
		{100, "5999", entryModeTap, true, 13},      // agent 2.5 up to 3, + 10
		{99, "5999", entryModeTap, true, 12},       // agent 2.475 down to 2, + 10
		{1000, "5999", entryModeTap, false, 20},    // small ticket 15.5 up to 16, + 4
		{999, "5999", entryModeTap, false, 19},     // small ticket 15.4845 down to 15, + 4
		{5000, "5411", entryModeTap, false, 63},    // grocery 52.5 up to 53, + 10
		{3000, "5999", entryModeTap, false, 50},    // card present 34.5 up to 35, + 15
		{3000, "5999", entryModeOnline, false, 65}, // online 49.5 up to 50, + 15
		{2999, "5999", entryModeOnline, false, 64}, // online 49.4835 down to 49, + 15
	} {
		if got := rules(tc.amount, tc.mcc, tc.entryMode, tc.agent); got != tc.want {
			t.Errorf("rules(%d, %s, %s, %v) = %d, want %d", tc.amount, tc.mcc, tc.entryMode, tc.agent, got, tc.want)
		}
	}
}

func TestRules_NeverAbovePurchase(t *testing.T) {
	for _, mcc := range []string{"5411", "5541", "5814", "5999"} {
		for _, mode := range []string{entryModeTap, entryModeOnline} {
			for _, agent := range []bool{false, true} {
				if got := rules(1, mcc, mode, agent); got != 1 {
					t.Errorf("rules(1, %s, %s, %v) = %d, want 1", mcc, mode, agent, got)
				}
			}
		}
	}
	if got := rules(10, "5999", entryModeTap, true); got != 10 { // 0 + 10
		t.Errorf("an agent card's 10 cents = %d, want 10", got)
	}
}

// The fee is the chosen rate's percentage rounded half up plus its fixed part, unless the total cap or the purchase
// amount is lower, which it then equals.
func TestRules_Property_FeeWithinOneCentOfTheRate(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		amount := rapid.Int64Range(1, maxAmount).Draw(t, "amount")
		mcc := rapid.SampledFrom([]string{"5411", "5812", "5814", "5541", "5542", "5999", "7011"}).Draw(t, "mcc")
		mode := rapid.SampledFrom([]string{entryModeTap, entryModeOnline}).Draw(t, "entryMode")
		agent := rapid.Bool().Draw(t, "agent")
		r := ruleFor(amount, mcc, mode, agent)
		fee := rules(amount, mcc, mode, agent)
		if fee < 0 || fee > amount {
			t.Fatalf("fee %d outside 0 to the amount %d", fee, amount)
		}
		// d is how far the fee's percentage part is from the exact rate, in ten-thousandths of a cent.
		d := (fee-r.flatMinor)*10_000 - amount*r.bp
		switch {
		case fee == amount || (r.capMinor > 0 && fee == r.capMinor):
			if d > 5000 {
				t.Fatalf("fee %d is capped though the rate %+v gives less on %d", fee, r, amount)
			}
		case d <= -5000 || d > 5000:
			t.Fatalf("fee %d on %d is %d ten-thousandths of a cent from the rate %+v, want half up", fee, amount, d, r)
		}
	})
}

func TestPresence_FromEntryMode(t *testing.T) {
	if !cardPresent("071") || cardPresent("081") {
		t.Errorf("071 must be card present and 081 online: %v, %v", cardPresent("071"), cardPresent("081"))
	}
	if tap, online := rules(3000, "5999", "071", false), rules(3000, "5999", "081", false); tap != 50 || online != 65 {
		t.Errorf("$30 at 5999: tap %d, online %d, want 50 and 65", tap, online)
	}
}

func TestRules_AgentFlagFromTheCardRange(t *testing.T) {
	if isAgentCard(mainCard) || !isAgentCard(agentCard) {
		t.Errorf("main card agent %v, agent card agent %v", isAgentCard(mainCard), isAgentCard(agentCard))
	}
	if got := purchaseInterchange("rules", 1000, "5411", entryModeTap, agentCard); got != 35 {
		t.Errorf("an agent card's $10 grocery purchase = %d, want 35", got)
	}
}

func TestInterchange_ModesAtTheCut(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int64
	}{{"rules", 12}, {"flat", 13}, {"off", 0}} { // $5.40 coffee tap: small ticket 8.37 down to 8, + 4; flat 8.1 down to 8, + 5
		if got := purchaseInterchange(tc.mode, 540, "5814", entryModeTap, mainCard); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.mode, got, tc.want)
		}
	}
}

func TestRefund_TakesBackItsShareOfInterchange(t *testing.T) {
	var l lifecycleInterchange
	l.capture(540, 12)
	if got := l.refund(100); got != 2 { // 100/540 of 12 is 2.22
		t.Errorf("a $1.00 refund of a $5.40 tap with 12 interchange takes back %d, want 2", got)
	}
}

func TestRefund_FullRefundTakesBackAllInterchange(t *testing.T) {
	var l lifecycleInterchange
	l.capture(540, 12)
	var got []int64
	for _, amount := range []int64{100, 200, 240} {
		got = append(got, l.refund(amount))
	}
	// Rounding each refund on its own would give 2, 4 and 5, one cent short.
	if got[0] != 2 || got[1] != 5 || got[2] != 5 || l.takenBack != 12 {
		t.Errorf("refunds of 100, 200 and 240 take back %v (total %d), want 2, 5, 5 (12)", got, l.takenBack)
	}
	var whole lifecycleInterchange
	whole.capture(540, 12)
	if got := whole.refund(540); got != 12 {
		t.Errorf("a full refund takes back %d, want 12", got)
	}
}

// Any interleaving of captures and refunds on one lifecycle: each take-back is between zero and its refund, the total
// never passes the earned interchange, and it equals it once everything captured is refunded.
func TestRefund_CumulativeTakeBackNeverExceedsInterchange(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var l lifecycleInterchange
		steps := rapid.IntRange(1, 20).Draw(t, "steps")
		for i := range steps {
			if l.refunded == l.captured || rapid.Bool().Draw(t, fmt.Sprint("capture", i)) {
				amount := rapid.Int64Range(1, maxAmount).Draw(t, fmt.Sprint("amount", i))
				l.capture(amount, rapid.Int64Range(0, amount).Draw(t, fmt.Sprint("fee", i)))
			} else {
				amount := rapid.Int64Range(1, l.captured-l.refunded).Draw(t, fmt.Sprint("refund", i))
				if got := l.refund(amount); got < 0 || got > amount {
					t.Fatalf("a refund of %d takes back %d", amount, got)
				}
			}
			if l.takenBack > l.earned {
				t.Fatalf("taken back %d is more than the %d earned", l.takenBack, l.earned)
			}
		}
		if rest := l.captured - l.refunded; rest > 0 {
			if got := l.refund(rest); got < 0 || got > rest {
				t.Fatalf("the last refund of %d takes back %d", rest, got)
			}
		}
		if l.takenBack != l.earned {
			t.Fatalf("fully refunded, taken back %d, want the %d earned", l.takenBack, l.earned)
		}
	})
}

// A cheaper capture after a refund lowers the lifecycle's rate, so the share already taken back is above the new target:
// the next refund takes back nothing rather than a negative amount, and the last one still makes the total exact.
func TestRefund_TakeBackNeverNegativeWhenTheShareFalls(t *testing.T) {
	var l lifecycleInterchange
	l.capture(1000, 20)
	if got := l.refund(1000); got != 20 {
		t.Fatalf("the first full refund takes back %d, want 20", got)
	}
	l.capture(100_000, 1200)
	if got := l.refund(100); got != 0 { // half_up(1100 × 1220 / 101000) − 20 = 13 − 20
		t.Errorf("a refund after the share fell takes back %d, want 0", got)
	}
	if got := l.refund(99_900); got != 1200 || l.takenBack != 1220 {
		t.Errorf("the rest takes back %d (total %d), want 1200 (1220)", got, l.takenBack)
	}
}

func TestRefund_HugeAmountsDoNotOverflow(t *testing.T) {
	var l lifecycleInterchange
	l.capture(999_999_999_998, 25_000_000_010)
	if got := l.refund(499_999_999_999); got != 12_500_000_005 {
		t.Errorf("half of the largest purchase takes back %d, want 12500000005", got)
	}
}

func TestRefund_NothingCapturedTakesBackNothing(t *testing.T) {
	var l lifecycleInterchange
	if got := l.refund(100); got != 0 {
		t.Errorf("a refund with nothing captured takes back %d, want 0", got)
	}
}

func TestInterchange_DefaultsToRules(t *testing.T) {
	s, err := New(nil, clock.System(), nil, Options{AcquirerID: "100001", ReplyTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Interchange(); got != "rules" {
		t.Errorf("the default is %q, want rules", got)
	}
	for _, mode := range []string{"rules", "flat", "off"} {
		if err := s.SetInterchange(mode); err != nil || s.Interchange() != mode {
			t.Errorf("SetInterchange(%q): %v, now %q", mode, err, s.Interchange())
		}
	}
	if err := s.SetInterchange("on"); err == nil {
		t.Error(`"on" was accepted`)
	}
}
