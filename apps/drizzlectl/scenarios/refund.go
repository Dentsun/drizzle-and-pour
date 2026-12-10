package scenarios

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Refund: a $5.40 purchase earns 12 cents of interchange under the rule table (small ticket, 1.55% + 4 cents). A $5.40
// refund of it credits the customer $5.40, takes the 12 cents back, and takes $5.28 off the day's net. It sets
// network-sim's interchange to the rule table and puts back the mode it found. The day nets are the whole date's, so
// they hold only when nothing else clears on the scenario's dates.
var Refund = Scenario{Name: "refund", Funding: 10000, Run: refund}

func refund(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	putBack, err := s.useInterchange(ctx, "rules")
	if err != nil {
		return r, err
	}
	defer func() { err = errors.Join(err, putBack()) }()
	if r.LifecycleID, err = s.tap(ctx, c, 540); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 540, true); err != nil {
		return r, err
	}
	if err := s.closedWithNet(ctx, &r, 528); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 9460, 0); err != nil {
		return r, err
	}
	if err := s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/refunds", "", map[string]any{"lifecycle_id": r.LifecycleID, "amount_minor": 540}, nil); err != nil {
		return r, err
	}
	if err := s.closedWithNet(ctx, &r, -528); err != nil {
		return r, err
	}
	return r, s.wantBalance(ctx, a, 10000, 0)
}

// closedWithNet closes the open day and checks that pour, the network's advice and the cut agree on its net.
func (s Stack) closedWithNet(ctx context.Context, r *Result, want int64) error {
	if err := s.closed(ctx, r); err != nil {
		return err
	}
	return s.wantNet(ctx, r.Days[len(r.Days)-1], want)
}

// wantNet checks that pour, the network's advice and the cut agree on a closed day's net.
func (s Stack) wantNet(ctx context.Context, d Day, want int64) error {
	var advice struct {
		NetMinor int64 `json:"net_minor"`
	}
	if err := s.call(ctx, http.MethodGet, s.NetworkSimURL+"/v1/settlement-advice/"+d.BusinessDate, "", nil, &advice); err != nil {
		return err
	}
	if got := d.Batch.GetNetMinor(); got != want || advice.NetMinor != want || d.NetMinor != want {
		return fmt.Errorf("%s net: pour %d, advice %d, cut %d, want %d in all three", d.BusinessDate, got, advice.NetMinor, d.NetMinor, want)
	}
	return nil
}
