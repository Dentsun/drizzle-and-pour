package load

import "github.com/Dentsun/drizzle-and-pour/test/e2e/harness"

// BurstRequest is the burst's run for network-sim's POST /v1/load: BurstTarget's taps, all on the one card, each for
// amountMinor. The card is funded for exactly one tap, so one is approved and the rest are declined 51.
func BurstRequest(card harness.LoadCard, amountMinor int64) harness.LoadRequest {
	return harness.LoadRequest{
		Cards:           []harness.LoadCard{card},
		RatePerSecond:   BurstTarget.Rate,
		DurationSeconds: BurstTarget.Seconds,
		AmountMinor:     amountMinor,
	}
}
