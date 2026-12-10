package cli

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"time"

	cardscen "github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/scenarios"
)

// payouts lists the outside shop's payouts from network-sim's acquirer API, with the shop's own merchant key: one line
// per business date. The range defaults to the seven days to today (UTC).
func (a *app) payouts(ctx context.Context, args []string) error {
	var from, to string
	if _, err := flags("payouts", args, nil, func(fs *flag.FlagSet) {
		fs.StringVar(&from, "from", "", "")
		fs.StringVar(&to, "to", "", "")
	}); err != nil {
		return err
	}
	last := a.Clock.Now().UTC()
	if to != "" {
		var err error
		if last, err = time.Parse(time.DateOnly, to); err != nil {
			return usageError{"payouts: --to must be YYYY-MM-DD"}
		}
	}
	first := last.AddDate(0, 0, -6)
	if from != "" {
		var err error
		if first, err = time.Parse(time.DateOnly, from); err != nil {
			return usageError{"payouts: --from must be YYYY-MM-DD"}
		}
	}
	if first.Format(time.DateOnly) > last.Format(time.DateOnly) {
		return usageError{"payouts: --from must not be after --to"}
	}
	key, err := cardscen.OutsideShopKey(a.Getenv(cardscen.MerchantKeysEnv))
	if err != nil {
		return fmt.Errorf("payouts reads the acquirer API with the shop's key: %w", err)
	}
	var out struct {
		Payouts []struct {
			BusinessDate     string `json:"business_date"`
			Status           string `json:"status"`
			CapturesMinor    int64  `json:"captures_minor"`
			RefundsMinor     int64  `json:"refunds_minor"`
			InterchangeMinor int64  `json:"interchange_minor"`
			FeeMinor         int64  `json:"fee_minor"`
			PayoutMinor      int64  `json:"payout_minor"`
			TxHash           string `json:"tx_hash"`
		} `json:"payouts"`
	}
	query := url.Values{"from": {first.Format(time.DateOnly)}, "to": {last.Format(time.DateOnly)}}
	if err := a.call(ctx, "GET", a.simURL+"/v1/acquirer/payouts?"+query.Encode(), key, "", nil, &out); err != nil {
		return err
	}
	for _, p := range out.Payouts {
		hash := p.TxHash
		if hash == "" {
			hash = "-"
		}
		a.printf("business_date %s status %s captures_minor %d refunds_minor %d interchange_minor %d fee_minor %d payout_minor %d tx_hash %s\n",
			p.BusinessDate, p.Status, p.CapturesMinor, p.RefundsMinor, p.InterchangeMinor, p.FeeMinor, p.PayoutMinor, hash)
	}
	return nil
}
