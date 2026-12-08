package scenarios

import "context"

// HoldExpiry: a $20.00 hold survives seven closes and expires at the eighth, and the funds are available again. A hold
// placed on business date D with the seven-day life survives the closes of D to D+6 and expires at the close of D+7.
var HoldExpiry = Scenario{Name: "hold-expiry", Funding: 10000, Run: holdExpiry}

func holdExpiry(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	if r.LifecycleID, err = s.tap(ctx, c, 2000); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 10000, 2000); err != nil {
		return r, err
	}
	for range 7 {
		if err := s.closed(ctx, &r); err != nil {
			return r, err
		}
	}
	if err := s.wantBalance(ctx, a, 10000, 2000); err != nil {
		return r, err
	}
	if err := s.wantHolds(ctx, a, Hold{r.LifecycleID, 2000}); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 10000, 0); err != nil {
		return r, err
	}
	return r, s.wantHolds(ctx, a)
}
