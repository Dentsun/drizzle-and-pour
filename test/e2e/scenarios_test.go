//go:build e2e

// Package e2e plays the acceptance scenarios through network-sim against the real services (ADR 0048). It needs the
// Compose stack (make up, make migrate, make connectors); make test-e2e runs all three first. When the stack is
// missing the tests skip, or fail when CI is set, so a job that forgot to start it cannot pass silently.
package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	coffeeShop = "SIMCOFFEE000001" // MCC 5814
	casino     = "SIMCASINO000001" // MCC 7995

	// treasuryFloatCents is what treasury holds before the scenarios run: the clearing days' nets plus the buffer.
	treasuryFloatCents = 200_000
)

var stack *harness.Stack

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := harness.Start(ctx)
	cancel()
	switch {
	case errors.Is(err, harness.ErrInfraDown) && os.Getenv("CI") == "":
		fmt.Println("e2e: skipped:", err)
		return 0
	case err != nil:
		fmt.Println("e2e:", err)
		return 1
	}
	stack = s
	defer s.Stop()
	// Every close with a positive net pays on chain, and treasury pays only from its net plus buffer.
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
	err = s.FundTreasury(ctx, treasuryFloatCents)
	cancel()
	if err != nil {
		fmt.Println("e2e:", err)
		s.Dump(os.Stderr)
		return 1
	}
	code := m.Run()
	if code != 0 {
		s.Dump(os.Stderr)
	}
	return code
}

func asCard(c harness.Card) map[string]string {
	return map[string]string{"pan": c.Number, "expiry": c.Expiry}
}

// funded signs a customer up, issues a card, waits until policy knows the card and then puts amountMinor on the account.
// The wait taps the card unfunded, so no hold can result.
func funded(t *testing.T, amountMinor int64) (harness.Customer, harness.Card) {
	t.Helper()
	cust := stack.NewCustomer(t)
	c := stack.IssueCard(t, cust)
	stack.ProbeUntil(t, c, 450, coffeeShop, "51")
	stack.Fund(t, cust, amountMinor)
	return cust, c
}

func wantBalance(t *testing.T, cust harness.Customer, posted, held int64) {
	t.Helper()
	got := stack.Balance(t, cust)
	if got.Posted != posted || got.Held != held || got.Available != posted-held {
		t.Errorf("balance posted %d held %d available %d, want %d, %d, %d", got.Posted, got.Held, got.Available, posted, held, posted-held)
	}
}

// Approved tap: a $4.50 tap at a coffee shop is approved and holds $4.50 of the $100.00.
func TestScenario_ApprovedTap_HoldsTheAmount(t *testing.T) {
	cust, c := funded(t, 10000)
	res := stack.Scenario(t, "approved-tap", map[string]any{"card": asCard(c)})
	if got := res.Codes(); !slices.Equal(got, []string{"00"}) || res.Steps[0].ApprovalCode == "" {
		t.Fatalf("codes %v approval %q, want one 00 with an approval code", got, res.Steps[0].ApprovalCode)
	}
	wantBalance(t, cust, 10000, 450)
	if holds := stack.Holds(t, cust); len(holds) != 1 || holds[0].HeldMinor != 450 || holds[0].LifecycleID != res.Steps[0].LifecycleID {
		t.Errorf("holds %+v, want one of $4.50 on lifecycle %s", holds, res.Steps[0].LifecycleID)
	}
}

// Decline matrix: each tap trips one rule; 14, 54, 62, 57, 61, 51, 12 in that order, and no hold once the matrix has run.
func TestScenario_DeclineMatrix_CodesInOrderAndNoHold(t *testing.T) {
	cust := stack.NewCustomer(t)
	plain, frozen, blocked, daily := stack.IssueCard(t, cust), stack.IssueCard(t, cust), stack.IssueCard(t, cust), stack.IssueCard(t, cust)
	stack.PatchCard(t, cust, frozen, map[string]any{"status": "frozen"})
	stack.PatchCard(t, cust, blocked, map[string]any{"blocked_mccs": []string{"7995"}})
	stack.PatchCard(t, cust, daily, map[string]any{"daily_limit_minor": 5000})
	// Each state reaches policy through Kafka: tap unfunded until the rule under test answers.
	stack.ProbeUntil(t, plain, 450, coffeeShop, "51")
	stack.ProbeUntil(t, frozen, 450, coffeeShop, "62")
	stack.ProbeUntil(t, blocked, 450, casino, "57")
	stack.ProbeUntil(t, daily, 5001, coffeeShop, "61")
	stack.Fund(t, cust, 10000)

	res := stack.Scenario(t, "decline-matrix", map[string]any{
		"plain": asCard(plain), "frozen": asCard(frozen), "blocked_category": asCard(blocked), "daily_limit": asCard(daily),
		"available_minor": 10000, "daily_limit_minor": 5000,
	})
	if got, want := res.Codes(), []string{"14", "54", "62", "57", "61", "51", "12"}; !slices.Equal(got, want) {
		t.Errorf("codes %v, want %v", got, want)
	}
	wantBalance(t, cust, 10000, 0)
	if holds := stack.Holds(t, cust); len(holds) != 0 {
		t.Errorf("holds %+v after the decline matrix, want none", holds)
	}
}

// Duplicate request: the same 0100 three times gives three identical replies and one hold.
func TestScenario_DuplicateRequest_OneHold(t *testing.T) {
	cust, c := funded(t, 10000)
	res := stack.Scenario(t, "duplicate-request", map[string]any{"card": asCard(c)})
	if len(res.Steps) != 3 {
		t.Fatalf("%d steps, want 3", len(res.Steps))
	}
	for _, s := range res.Steps {
		if s.ResponseCode != "00" || s.ApprovalCode == "" || s.ApprovalCode != res.Steps[0].ApprovalCode || s.LifecycleID != res.Steps[0].LifecycleID {
			t.Errorf("step %+v differs from the first: want the same approval code and lifecycle", s)
		}
	}
	wantBalance(t, cust, 10000, 450)
	if holds := stack.Holds(t, cust); len(holds) != 1 {
		t.Errorf("%d holds, want 1", len(holds))
	}
}

// Race for the last funds: 20 concurrent $5.00 taps on $5.00 give one approval and nineteen 51.
func TestScenario_RaceLastFunds_OneApproval(t *testing.T) {
	cust, steps, counts := raceLastFunds(t)
	if steps != 20 || counts["00"] != 1 || counts["51"] != 19 {
		t.Errorf("%d taps with codes %v, want one 00 and nineteen 51", steps, counts)
	}
	wantBalance(t, cust, 500, 500)
}

// The same race at card-auth's production budgets, which make test-e2e runs in a go test of its own, without the roomy
// ones. The card's taps queue in card-auth and the tail of the line runs out of deadline, so a 91 is allowed (ADR 0119);
// a second approval, a leaked hold or a tap with no reply is not (INV-4).
func TestScenario_RaceLastFunds_AtMostOneApprovalAtProductionBudgets(t *testing.T) {
	requireProductionBudgets(t)
	cust, steps, counts := raceLastFunds(t)
	t.Logf("codes at production budgets: %v", counts)
	if counts["00"] == 0 {
		t.Log("WARNING: no tap approved; the card's leader itself ran out of deadline")
	}
	if steps != 20 || counts["00"] > 1 || counts["00"]+counts["51"]+counts["91"] != 20 {
		t.Errorf("%d taps with codes %v, want at most one 00 and every other tap 51 or 91", steps, counts)
	}
	// A 91 may come after its hold was placed; the void loop releases it.
	harness.Eventually(t, fmt.Sprintf("%d holds once the void loop has run", counts["00"]), 15*time.Second, func() bool {
		return len(stack.Holds(t, cust)) == counts["00"]
	})
	wantBalance(t, cust, 500, 500*int64(counts["00"]))
}

// raceLastFunds plays the race on a fresh card with $5.00 and counts the replies by codeOf, so a missing reply is "empty".
func raceLastFunds(t *testing.T) (harness.Customer, int, map[string]int) {
	t.Helper()
	cust, c := funded(t, 500)
	res := stack.Scenario(t, "race-last-funds", map[string]any{"card": asCard(c)})
	counts := map[string]int{}
	for _, st := range res.Steps {
		counts[codeOf(st)]++
	}
	return cust, len(res.Steps), counts
}

// Reversal: a reversal releases the hold once; the same reversal again changes nothing; a timeout reversal leaves no hold.
func TestScenario_Reversal_ReleasedOnceThenTimeoutReversal(t *testing.T) {
	cust, c := funded(t, 10000)
	tap := stack.Authorize(t, c, 450, coffeeShop)
	if tap.ResponseCode != "00" {
		t.Fatalf("tap answered %q, want 00", tap.ResponseCode)
	}
	wantBalance(t, cust, 10000, 450)

	for i, name := range []string{"reversal", "the same reversal again"} {
		if r := stack.Reverse(t, tap.LifecycleID); r.ResponseCode != "00" {
			t.Fatalf("%s answered %q, want 00", name, r.ResponseCode)
		}
		wantBalance(t, cust, 10000, 0)
		if holds := stack.Holds(t, cust); len(holds) != 0 {
			t.Errorf("after reversal %d: holds %+v, want none", i+1, holds)
		}
	}

	res := stack.Scenario(t, "reversal", map[string]any{"card": asCard(c)})
	if len(res.Steps) != 4 {
		t.Fatalf("%d steps, want 4 (tap, reversal, reversal_again, tap_reply_lost)", len(res.Steps))
	}
	last := res.Steps[len(res.Steps)-1]
	if !last.TimedOut || last.TimeoutReversalCode != "00" {
		t.Errorf("last step %+v, want a timeout answered by a 00 timeout reversal", last)
	}
	// The lost 0100 and its reversal race: either the hold is placed and then released (or voided), or the reversal
	// leaves a tombstone and the 0100 is refused. Both end with no hold.
	harness.Eventually(t, "no hold left after the timeout reversal", 15*time.Second, func() bool {
		return len(stack.Holds(t, cust)) == 0 && stack.Balance(t, cust).Held == 0
	})
	wantBalance(t, cust, 10000, 0)
}
