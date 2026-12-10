package sim

import (
	"context"
	"time"
)

// LifecyclePayout is a payout as the control API shows it for one payment (ADR 0128): which merchant, which day, how
// much, and the transfer. UpdatedAt is when the payout last changed status.
type LifecyclePayout struct {
	MerchantID    string    `json:"merchant_id"`
	BusinessDate  string    `json:"business_date"`
	Status        string    `json:"status"`
	Currency      string    `json:"currency"`
	PayoutMinor   int64     `json:"payout_minor"`
	PayoutAddress string    `json:"payout_address"`
	TxHash        string    `json:"tx_hash"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// PayoutsOfLifecycle lists the payouts of the days the payment cleared on, by date. A day with no payout row yet (not
// settled, or the payer has not run) is simply absent. A pending payout shows no hash, as on the acquirer route.
func (s *Sim) PayoutsOfLifecycle(ctx context.Context, lifecycleID string) ([]LifecyclePayout, error) {
	rows, err := s.q.ListLifecyclePayouts(ctx, lifecycleID)
	if err != nil {
		return nil, err
	}
	out := make([]LifecyclePayout, 0, len(rows))
	for _, r := range rows {
		p := LifecyclePayout{MerchantID: r.MerchantID, BusinessDate: r.BusinessDate.Format(dateLayout), Status: r.Status,
			Currency: r.Currency, PayoutMinor: r.PayoutMinor, UpdatedAt: r.UpdatedAt}
		if r.PayoutAddress != nil {
			p.PayoutAddress = *r.PayoutAddress
		}
		if r.TxHash != nil && r.Status != "pending" {
			p.TxHash = *r.TxHash
		}
		out = append(out, p)
	}
	return out, nil
}
