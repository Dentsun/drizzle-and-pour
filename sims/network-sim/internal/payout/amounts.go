package payout

import (
	"fmt"
	"math"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

// feeDivisor makes the acquirer fee 0.50% of captures. Captures are never negative, so integer division rounds down.
const feeDivisor = 200

// Amounts is one merchant's share of one business day, in minor units. Interchange and the payout may be negative.
type Amounts struct {
	CapturesMinor, RefundsMinor, InterchangeMinor, FeeMinor, PayoutMinor int64
}

// Compute is the payout: captures less refunds less net interchange less the acquirer fee, 0.50% of captures rounded
// down to the cent. The payouts table checks the same formula.
func Compute(captures, refunds, interchange int64) Amounts {
	fee := captures / feeDivisor
	return Amounts{
		CapturesMinor: captures, RefundsMinor: refunds, InterchangeMinor: interchange,
		FeeMinor: fee, PayoutMinor: captures - refunds - interchange - fee,
	}
}

// Key is the payout's idempotency key: one payout per merchant and business date.
func Key(merchant string, date time.Time) string {
	return "payout:" + merchant + ":" + date.Format(time.DateOnly)
}

// baseUnits is the payout in USDC base units, refused rather than wrapped when it would pass int64.
func baseUnits(payoutMinor int64) (int64, error) {
	if payoutMinor > math.MaxInt64/usdc.BaseUnitsPerCent {
		return 0, fmt.Errorf("payout of %d cents is beyond int64 base units", payoutMinor)
	}
	return usdc.BaseFromCents(payoutMinor), nil
}
