package scenarios

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// AgentRules: on an agent's card, a merchant off the sub-account's list is 57, an amount over its limit 61, frozen 62
// and past its expiry 54, in that order, and none of them leaves a hold on the funded sub-account. Every probe is over
// the limit or off the list, so a probe that arrives before policy has caught up is declined and never approved. The
// sub-account expires 50 seconds after it is created.
var AgentRules = Scenario{Name: "agent-rules", Funding: 10000, NoCard: true, Run: agentRules}

const (
	// grocer is the simulator's grocery store (MCC 5411), off the agent's list.
	grocer       = "SIMGROCER000001"
	agentExpires = 50 * time.Second
)

func agentRules(ctx context.Context, s Stack, a Account, _ Card) (r Result, err error) {
	cl, err := s.newClient(ctx, a)
	if err != nil {
		return r, err
	}
	expires := s.Clock.Now().Add(agentExpires)
	sub, err := s.createSubaccount(ctx, cl, a, map[string]any{
		"name": "scenario", "reference": uuid.NewString(),
		"per_txn_limit_minor": 1000, "allowed_merchants": []string{CoffeeShop}, "expires_at": expires.UTC().Format(time.RFC3339),
	}, http.StatusCreated)
	if err != nil {
		return r, err
	}
	id, card := sub.Subaccount.ID, sub.Card
	if err := s.allocate(ctx, cl, id, 4000); err != nil {
		return r, err
	}
	unheld := func(after string) error {
		if err := s.wantSubaccountBalance(ctx, cl, id, "agent", 4000, 0); err != nil {
			return fmt.Errorf("after %s: %w", after, err)
		}
		return nil
	}

	if err := s.Probe(ctx, card, 450, grocer, "57"); err != nil {
		return r, err
	}
	if err := unheld("a merchant off its list"); err != nil {
		return r, err
	}
	if _, err := s.tapAt(ctx, card, 2000, CoffeeShop, "61"); err != nil {
		return r, fmt.Errorf("an amount over its limit: %w", err)
	}
	if err := unheld("an amount over its limit"); err != nil {
		return r, err
	}
	if err := s.patchSubaccount(ctx, cl, id, map[string]any{"status": "frozen"}); err != nil {
		return r, err
	}
	if err := s.Probe(ctx, card, 2000, CoffeeShop, "62"); err != nil {
		return r, err
	}
	if err := unheld("a frozen sub-account"); err != nil {
		return r, err
	}
	if left := expires.Sub(s.Clock.Now()); left < 5*time.Second {
		return r, fmt.Errorf("the sub-account expired before the frozen step finished (%s left): the run is too slow for its %s expiry", left, agentExpires)
	}
	if err := s.patchSubaccount(ctx, cl, id, map[string]any{"status": "active"}); err != nil {
		return r, err
	}
	if err := s.Probe(ctx, card, 2000, CoffeeShop, "54"); err != nil {
		return r, err
	}
	return r, unheld("an expired sub-account")
}
