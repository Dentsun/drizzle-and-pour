package sim

import (
	"context"
	"slices"
	"time"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

// Payout is one merchant's payout for one business day, as the acquirer API shows it (ADR 0127).
type Payout struct {
	BusinessDate     string `json:"business_date"`
	Status           string `json:"status"`
	Currency         string `json:"currency"`
	CapturesMinor    int64  `json:"captures_minor"`
	RefundsMinor     int64  `json:"refunds_minor"`
	InterchangeMinor int64  `json:"interchange_minor"`
	FeeMinor         int64  `json:"fee_minor"`
	PayoutMinor      int64  `json:"payout_minor"`
	// PayoutAddress and TxHash are empty when there is none. A pending payout shows no hash: its bytes may not have
	// been broadcast yet.
	PayoutAddress       string   `json:"payout_address"`
	TxHash              string   `json:"tx_hash"`
	CaptureLifecycleIDs []string `json:"capture_lifecycle_ids"`
	RefundLifecycleIDs  []string `json:"refund_lifecycle_ids"`
}

// Payouts lists merchant's payouts dated from to to, inclusive, by date, each with the lifecycle IDs of the day's
// captures and refunds in file order. A lifecycle captured twice in a day is listed once.
func (s *Sim) Payouts(ctx context.Context, merchant string, from, to time.Time) ([]Payout, error) {
	rows, err := s.q.ListMerchantPayouts(ctx, db.ListMerchantPayoutsParams{MerchantID: merchant, FromDate: from, ToDate: to})
	if err != nil {
		return nil, err
	}
	records, err := s.q.ListPayoutLifecycles(ctx, db.ListPayoutLifecyclesParams{MerchantID: merchant, FromDate: from, ToDate: to})
	if err != nil {
		return nil, err
	}
	out := make([]Payout, 0, len(rows))
	byDate := map[string]int{}
	for _, r := range rows {
		p := Payout{
			BusinessDate: r.BusinessDate.Format(dateLayout), Status: r.Status, Currency: r.Currency,
			CapturesMinor: r.CapturesMinor, RefundsMinor: r.RefundsMinor, InterchangeMinor: r.InterchangeMinor,
			FeeMinor: r.FeeMinor, PayoutMinor: r.PayoutMinor,
			CaptureLifecycleIDs: []string{}, RefundLifecycleIDs: []string{},
		}
		if r.PayoutAddress != nil {
			p.PayoutAddress = *r.PayoutAddress
		}
		if r.TxHash != nil && r.Status != "pending" {
			p.TxHash = *r.TxHash
		}
		byDate[p.BusinessDate] = len(out)
		out = append(out, p)
	}
	for _, rec := range records {
		i, ok := byDate[rec.BusinessDate.Format(dateLayout)]
		if !ok {
			continue
		}
		ids := &out[i].CaptureLifecycleIDs
		if rec.Kind == "refund" {
			ids = &out[i].RefundLifecycleIDs
		}
		if !slices.Contains(*ids, rec.LifecycleID) {
			*ids = append(*ids, rec.LifecycleID)
		}
	}
	return out, nil
}
