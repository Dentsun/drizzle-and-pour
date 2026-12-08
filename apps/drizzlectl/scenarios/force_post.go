package scenarios

import (
	"context"
	"net/http"
)

// ForcePost: a clearing record for a card nobody authorized posts $12.00. Pour raises a force_post exception for it.
var ForcePost = Scenario{Name: "force-post", Funding: 10000, Run: forcePost}

func forcePost(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	var q struct {
		LifecycleID string `json:"lifecycle_id"`
	}
	body := map[string]any{"pan": c.Number, "expiry": c.Expiry, "amount_minor": 1200, "mcc": coffeeMCC, "merchant": CoffeeShop}
	if err := s.call(ctx, http.MethodPost, s.NetworkSimURL+"/v1/force-posts", "", body, &q); err != nil {
		return r, err
	}
	r.LifecycleID = q.LifecycleID
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	return r, s.wantBalance(ctx, a, 8800, 0)
}
