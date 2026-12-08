package scenarios

import "context"

// SplitShipment clears $60.00 in two shipments on two days: $25.00 not final leaves $35.00 held, $35.00 final leaves
// none.
var SplitShipment = Scenario{Name: "split-shipment", Funding: 10000, Run: splitShipment}

func splitShipment(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	if r.LifecycleID, err = s.tap(ctx, c, 6000); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 2500, false); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 7500, 3500); err != nil {
		return r, err
	}
	if err := s.wantHolds(ctx, a, Hold{r.LifecycleID, 3500}); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 3500, true); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 4000, 0); err != nil {
		return r, err
	}
	return r, s.wantHolds(ctx, a)
}
