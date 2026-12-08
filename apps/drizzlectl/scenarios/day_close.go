package scenarios

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// DayClose: a day with two purchases, a refund of an earlier day's purchase and interchange under the rule table nets
// to the network's advice, one USDC transfer pays it, and network-sim says the day was paid by that transfer. The
// earlier $31.70 earned 48 cents (category, 1.19% + 10), so its $5.00 refund takes back 8 (half up of 7.57). The two
// purchases earn 23 (small ticket, $12.30) and 36 (category, $22.10), so the day nets $28.89. It sets network-sim's
// interchange to the rule table and puts back the mode it found. Both days must settle, so the stack's treasury must
// hold the nets.
var DayClose = Scenario{Name: "day-close", Funding: 20000, Run: dayClose}

const (
	// DayCloseNet is the second day's net: the purchases less the refund, less their interchange less its take-back.
	DayCloseNet = 1230 + 2210 - 500 - (23 + 36 - 8)
	// paidWithin covers network-sim seeing the payment 10 blocks after it is mined.
	paidWithin = 3 * time.Minute
)

func dayClose(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	putBack, err := s.useInterchange(ctx, "rules")
	if err != nil {
		return r, err
	}
	defer func() { err = errors.Join(err, putBack()) }()
	if r, err = DayCloseFirstDay(ctx, s, a, c); err != nil {
		return r, err
	}
	second, err := DayCloseSecondDay(r.LifecycleID)(ctx, s, a, c)
	r.Days = append(r.Days, second.Days...)
	return r, err
}

// DayCloseFirstDay is the day close's first day: a $31.70 purchase cleared and settled. The result's lifecycle is the
// purchase the second day refunds. The end-to-end test runs the two days apart, to read the ledger and the chain between.
func DayCloseFirstDay(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	if r.LifecycleID, err = s.tap(ctx, c, 3170); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 3170, true); err != nil {
		return r, err
	}
	if err := s.settled(ctx, &r); err != nil {
		return r, err
	}
	return r, s.wantBalance(ctx, a, 20000-3170, 0)
}

// DayCloseSecondDay is the day close's second day: two purchases and a $5.00 refund of the earlier one, settled for
// DayCloseNet, with pour, the advice and the cut agreeing on the net and network-sim confirming the batch's transfer.
func DayCloseSecondDay(earlier string) func(context.Context, Stack, Account, Card) (Result, error) {
	return func(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
		r.LifecycleID = earlier
		for _, amount := range []int64{1230, 2210} {
			lifecycle, err := s.tap(ctx, c, amount)
			if err != nil {
				return r, err
			}
			if err := s.capture(ctx, lifecycle, amount, true); err != nil {
				return r, err
			}
		}
		if err := s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/refunds", "", map[string]any{"lifecycle_id": earlier, "amount_minor": 500}, nil); err != nil {
			return r, err
		}
		if err := s.settled(ctx, &r); err != nil {
			return r, err
		}
		if err := s.wantNet(ctx, r.Days[len(r.Days)-1], DayCloseNet); err != nil {
			return r, err
		}
		if err := s.wantPaid(ctx, r.Days[len(r.Days)-1]); err != nil {
			return r, err
		}
		return r, s.wantBalance(ctx, a, 20000-3170-1230-2210+500, 0)
	}
}

// settled closes the open day onto r.Days and fails unless pour paid and posted its net.
func (s Stack) settled(ctx context.Context, r *Result) error {
	d, err := s.CloseDay(ctx)
	if err != nil {
		return err
	}
	r.Days = append(r.Days, d)
	if d.Batch.GetStatus() != "settled" {
		return fmt.Errorf("%s is %s (block reason %q) with net %d, want settled", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetBlockReason(), d.Batch.GetNetMinor())
	}
	return nil
}

// wantPaid waits until network-sim's wallet has the day's net at 10 confirmations, and checks it came in the batch's
// transfer.
func (s Stack) wantPaid(ctx context.Context, d Day) error {
	var paid struct {
		Settled  bool   `json:"settled"`
		NetMinor int64  `json:"net_minor"`
		TxHash   string `json:"tx_hash"`
	}
	if err := s.await(ctx, "network-sim confirms "+d.BusinessDate+" was paid", paidWithin, func(ctx context.Context) (bool, error) {
		err := s.call(ctx, http.MethodGet, s.NetworkSimURL+"/v1/settlements/"+d.BusinessDate, "", nil, &paid)
		return paid.Settled, err
	}); err != nil {
		return err
	}
	if tx := d.Batch.GetTxHash(); tx == "" || !strings.EqualFold(paid.TxHash, tx) || paid.NetMinor != d.Batch.GetNetMinor() {
		return fmt.Errorf("network-sim says %s was paid by %s for %d, want the batch's transfer %s for %d", d.BusinessDate, paid.TxHash, paid.NetMinor, tx, d.Batch.GetNetMinor())
	}
	return nil
}
