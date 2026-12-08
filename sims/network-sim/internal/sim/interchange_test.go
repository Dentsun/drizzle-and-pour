package sim

import (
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
