package scenarios

import "context"

// Tip: $4.50 authorized and $5.40 cleared posts $5.40 and ends the hold.
var Tip = Scenario{Name: "tip", Funding: 10000, Run: tip}

func tip(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	if r.LifecycleID, err = s.tap(ctx, c, 450); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 10000, 450); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 540, true); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 9460, 0); err != nil {
		return r, err
	}
	return r, s.wantHolds(ctx, a)
}
