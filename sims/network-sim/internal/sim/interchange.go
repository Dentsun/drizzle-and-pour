package sim

import (
	"fmt"
	"slices"
	"strings"
)

// Interchange is priced when the day is cut (ADR 0088, ADR 0100). Rates are integer basis points (1 bp is 0.01%), so
// no float touches money. The rates are modelled, not any network's real ones.

// interchangeModes are the values of the switch: the rule table (the default), one flat rate, or none.
var interchangeModes = []string{"rules", "flat", "off"}

const (
	// The DE22 entry modes the simulator sends: a tap at a terminal, and a payment through the acquirer API.
	entryModeTap    = "071"
	entryModeOnline = "081"
	// agentRange is the card range agents' cards are issued from (ADR 0101).
	agentRange = "999943"
	// smallTicketMaxMinor is the largest small-ticket purchase, $15.00.
	smallTicketMaxMinor = 1500
)

// rate is a share of the amount in basis points plus a fixed part, the total capped at capMinor when it is set.
type rate struct{ bp, flatMinor, capMinor int64 }

var (
	flatRate        = rate{bp: 150, flatMinor: 5}
	agentRate       = rate{bp: 250, flatMinor: 10}
	smallTicketRate = rate{bp: 155, flatMinor: 4}
	categoryRates   = map[string]rate{
		"5411": {bp: 105, flatMinor: 10},                // grocery
		"5812": {bp: 119, flatMinor: 10},                // restaurants
		"5814": {bp: 119, flatMinor: 10},                // fast food
		"5541": {bp: 115, flatMinor: 25, capMinor: 110}, // fuel
		"5542": {bp: 115, flatMinor: 25, capMinor: 110}, // fuel, automated
	}
	cardPresentRate = rate{bp: 115, flatMinor: 15}
	onlineRate      = rate{bp: 165, flatMinor: 15}
)

// fee is the rate on amount: the share rounded half up to the cent, plus the fixed part, capped, and never above the
// amount (the ledger refuses more). amount is at most maxAmount, so the product fits in an int64.
func (r rate) fee(amount int64) int64 {
	f := (amount*r.bp+5000)/10_000 + r.flatMinor
	if r.capMinor > 0 {
		f = min(f, r.capMinor)
	}
	return min(f, amount)
}

// ruleFor is the rate of the first tier that matches: agent card, small ticket, category, then card presence.
func ruleFor(amount int64, mcc, entryMode string, agent bool) rate {
	if agent {
		return agentRate
	}
	if amount <= smallTicketMaxMinor {
		return smallTicketRate
	}
	if r, ok := categoryRates[mcc]; ok {
		return r
	}
	if cardPresent(entryMode) {
		return cardPresentRate
	}
	return onlineRate
}

// rules is a purchase's interchange under the rule table.
func rules(amount int64, mcc, entryMode string, agent bool) int64 {
	return ruleFor(amount, mcc, entryMode, agent).fee(amount)
}

// cardPresent reads DE22: a tap is card present; anything else the simulator sends is online.
func cardPresent(entryMode string) bool { return entryMode == entryModeTap }

// isAgentCard tells an agent's card by its range.
// shortcut: a local copy of the agent prefix, swap in platform/pan's agent check once it exists.
func isAgentCard(pan string) bool { return strings.HasPrefix(pan, agentRange) }

// purchaseInterchange is a purchase's interchange under the mode in force when its day is cut.
func purchaseInterchange(mode string, amount int64, mcc, entryMode, pan string) int64 {
	switch mode {
	case "rules":
		return rules(amount, mcc, entryMode, isAgentCard(pan))
	case "flat":
		return flatRate.fee(amount)
	}
	return 0
}

// Interchange returns the switch: "rules", "flat" or "off".
func (s *Sim) Interchange() string { return *s.mode.Load() }

// SetInterchange sets the switch. It is process state: a restart returns to the configured start value.
func (s *Sim) SetInterchange(mode string) error {
	if !slices.Contains(interchangeModes, mode) {
		return fmt.Errorf(`%w: mode must be "rules", "flat" or "off"`, ErrInvalid)
	}
	s.mode.Store(&mode)
	return nil
}
