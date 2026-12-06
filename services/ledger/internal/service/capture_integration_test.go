//go:build integration

package service_test

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

var (
	active   = ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
	captured = ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED
	reversed = ledgerv1.HoldStatus_HOLD_STATUS_REVERSED
	expired  = ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED

	matched   = ledgerv1.MatchKind_MATCH_KIND_MATCHED
	late      = ledgerv1.MatchKind_MATCH_KIND_LATE
	forcePost = ledgerv1.MatchKind_MATCH_KIND_FORCE_POST

	// afterExpiry is a cut-off after holdExpiry, so ExpireHolds at it expires every hold placed with holdExpiry.
	afterExpiry = holdExpiry.AsTime().Add(time.Hour)
	invalidPost = commonv1.Reason_REASON_INVALID_POSTING
)

func (e *env) capture(ctx context.Context, key, lifecycle, accountID string, amount, interchange int64, final bool) (*ledgerv1.CaptureHoldResponse, error) {
	return e.client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
		IdempotencyKey: key, LifecycleId: lifecycle, AccountId: accountID, Amount: usd(amount),
		InterchangeMinor: interchange, Final: final, BusinessDate: "2026-12-04",
	})
}

func (e *env) mustCapture(t *testing.T, key, lifecycle, accountID string, amount, interchange int64, final bool) *ledgerv1.CaptureHoldResponse {
	t.Helper()
	resp, err := e.capture(ctxT(t), key, lifecycle, accountID, amount, interchange, final)
	if err != nil {
		t.Fatalf("capture %s: %v", key, err)
	}
	return resp
}

func (e *env) expire(ctx context.Context, asOf time.Time) (*ledgerv1.ExpireHoldsResponse, error) {
	return e.client.ExpireHolds(ctx, &ledgerv1.ExpireHoldsRequest{AsOf: timestamppb.New(asOf)})
}

func (e *env) mustExpire(t *testing.T, asOf time.Time) *ledgerv1.ExpireHoldsResponse {
	t.Helper()
	resp, err := e.expire(ctxT(t), asOf)
	if err != nil {
		t.Fatalf("expire holds as of %v: %v", asOf, err)
	}
	return resp
}

func (e *env) placeExpiring(t *testing.T, key, accountID, lifecycle string, minor int64, expiresAt time.Time) *ledgerv1.Hold {
	t.Helper()
	resp, err := e.client.PlaceHold(ctxT(t), &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: key, AccountId: accountID, LifecycleId: lifecycle, Amount: usd(minor), ExpiresAt: timestamppb.New(expiresAt),
	})
	if err != nil {
		t.Fatalf("place %s: %v", key, err)
	}
	return resp.Hold
}

func requireCaptured(t *testing.T, resp *ledgerv1.CaptureHoldResponse, kind ledgerv1.MatchKind, overdrawn bool) {
	t.Helper()
	if resp.GetMatchKind() != kind || resp.GetOverdrawn() != overdrawn {
		t.Fatalf("capture = match %s overdrawn %v, want %s %v", resp.GetMatchKind(), resp.GetOverdrawn(), kind, overdrawn)
	}
}

func requireEntries(t *testing.T, tx *ledgerv1.Transaction, want ...*ledgerv1.Entry) {
	t.Helper()
	if tx.GetType() != "clearing" || len(tx.GetEntries()) != len(want) {
		t.Fatalf("transaction = %v, want a clearing with %d entries", tx, len(want))
	}
	for i, w := range want {
		if g := tx.Entries[i]; g.AccountCode != w.AccountCode || g.Direction != w.Direction || g.AmountMinor != w.AmountMinor {
			t.Fatalf("entry %d = %v, want %v", i, g, w)
		}
	}
}

func (e *env) requireBalance(t *testing.T, code string, posted, held int64) {
	t.Helper()
	if b := e.balance(t, code); b.PostedMinor != posted || b.HeldMinor != held {
		t.Fatalf("%s = posted %d held %d, want %d %d", code, b.PostedMinor, b.HeldMinor, posted, held)
	}
}

func (e *env) requireClearings(t *testing.T, n int) {
	t.Helper()
	if got := e.countWhere(t, "select count(*) from transactions where type = 'clearing'"); got != n {
		t.Fatalf("%d clearing transactions, want %d", got, n)
	}
}

// requireHoldUnchanged fails unless the stored hold equals before in every field, updated_at included.
func (e *env) requireHoldUnchanged(t *testing.T, before *ledgerv1.Hold) {
	t.Helper()
	got := e.hold(t, before.LifecycleId)
	if got.String() != before.String() {
		t.Fatalf("hold changed:\n before %v\n after  %v", before, got)
	}
}

// Design doc section 3, steps 1 to 6, with the hold of step 4 placed through the service.
func TestCaptureHold_WorkedExample(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	steps := []struct {
		name string
		do   func()
		want int64 // debit-normal total afterwards
	}{
		{"seed capital", func() {
			e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 100000), credit("equity_capital", 100000))
		}, 100000},
		{"alice deposits", func() {
			e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 10000), credit("customer:alice", 10000))
			e.requireBalance(t, "customer:alice", 10000, 0)
		}, 110000},
		{"sweep", func() {
			e.mustPost(t, "swp-1", "sweep", debit("treasury_usdc", 10000), credit("deposit_usdc", 10000))
			e.requireBalance(t, "treasury_usdc", 110000, 0)
		}, 110000},
		{"authorization", func() {
			alice := e.balance(t, "customer:alice").AccountId
			e.mustPlace(t, "hold:L1", alice, "L1", 2000)
			if b := e.balance(t, "customer:alice"); b.PostedMinor != 10000 || b.HeldMinor != 2000 || b.AvailableMinor != 8000 {
				t.Fatalf("alice = %v, want posted 10000 held 2000 available 8000", b)
			}
		}, 110000},
		{"clearing of a tip", func() {
			alice := e.balance(t, "customer:alice").AccountId
			resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true)
			requireCaptured(t, resp, matched, false)
			requireEntries(t, resp.Transaction, debit("customer:alice", 2200), credit("network_payable", 2162), credit("interchange_revenue", 38))
			if resp.Transaction.IdempotencyKey != "clr:F1:1" || resp.Transaction.BusinessDate != "2026-12-04" {
				t.Fatalf("transaction = %v", resp.Transaction)
			}
			requireHold(t, resp.Hold, captured, 2000, 0)
			if resp.Hold.CapturedMinor != 2200 {
				t.Fatalf("captured_minor = %d, want 2200", resp.Hold.CapturedMinor)
			}
			e.requireBalance(t, "customer:alice", 7800, 0)
			e.requireBalance(t, "network_payable", 2162, 0)
			e.requireBalance(t, "interchange_revenue", 38, 0)
			requireHold(t, e.hold(t, "L1"), captured, 2000, 0)
		}, 110000},
		{"settlement", func() {
			e.mustPost(t, "stl-1", "settlement", debit("network_payable", 2162), credit("treasury_usdc", 2162))
			e.requireBalance(t, "network_payable", 0, 0)
			e.requireBalance(t, "treasury_usdc", 107838, 0)
		}, 107838},
	}
	for _, s := range steps {
		s.do()
		if got := e.assertTrialBalance(t); got != s.want {
			t.Fatalf("after %s: debit-normal total %d, want %d", s.name, got, s.want)
		}
		e.db.AssertHeldMatchesActiveHolds(t)
	}
}

func TestCaptureHold_PostsExactlyOnce(t *testing.T) {
	cases := map[string]struct {
		funds, hold int64
		amount      int64 // default 200
		setup       func(e *env, t *testing.T, alice string)
		final       bool
		kind        ledgerv1.MatchKind
		overdrawn   bool
		heldAfter   int64
	}{
		"matched final":   {funds: 10000, hold: 2000, final: true, kind: matched},
		"matched partial": {funds: 10000, hold: 2000, final: false, kind: matched, heldAfter: 1800},
		"force post":      {funds: 10000, hold: 0, final: true, kind: forcePost},
		"late after expiry": {funds: 10000, hold: 2000, final: true, kind: late,
			setup: func(e *env, t *testing.T, alice string) { e.mustExpire(t, afterExpiry) }},
		"overdrawn": {funds: 100, hold: 50, amount: 500, final: true, kind: matched, overdrawn: true},
		// The first answer is overdrawn=false (posted 100 afterwards), but a repeat that recomputed from the balance
		// it finds (posted 100, minus 200 again) would say true. Concurrent callers all reach the insert before any
		// has committed, so they also exercise the answer taken from the row that lost the insert.
		"force post, not overdrawn": {funds: 300, hold: 0, final: true, kind: forcePost},
		"matched, not overdrawn":    {funds: 300, hold: 50, final: true, kind: matched},
	}
	for name, tc := range cases {
		for _, mode := range []string{"duplicate", "concurrent"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				e := newEnv(t)
				alice := e.customer(t, "alice", tc.funds)
				if tc.hold > 0 {
					e.mustPlace(t, "hold:L1", alice, "L1", tc.hold)
				}
				if tc.setup != nil {
					tc.setup(e, t, alice)
				}
				amount := cmp.Or(tc.amount, 200)
				ctx := ctxT(t)
				var first atomic.Pointer[ledgerv1.CaptureHoldResponse]
				call := func() (string, error) {
					resp, err := e.capture(ctx, "clr:F1:1", "L1", alice, amount, 4, tc.final)
					if err != nil {
						return "", err
					}
					first.CompareAndSwap(nil, resp)
					return wire(resp)
				}
				if mode == "duplicate" {
					idempotencytest.Duplicate(t, call)
				} else {
					idempotencytest.Concurrent(t, 20, call)
				}
				requireCaptured(t, first.Load(), tc.kind, tc.overdrawn)
				e.requireClearings(t, 1)
				e.requireBalance(t, "customer:alice", tc.funds-amount, tc.heldAfter)
				e.requireBalance(t, "network_payable", amount-4, 0)
				e.requireBalance(t, "interchange_revenue", 4, 0)
				if tc.hold > 0 && tc.kind == matched {
					h := e.hold(t, "L1")
					if h.CapturedMinor != amount || (tc.final && h.Status != captured) {
						t.Fatalf("hold = %v: a repeat must not settle it a second time", h)
					}
				}
				wantEvents := boolInt(tc.kind == matched)
				if n := e.eventCount(t, "capture"); int64(n) != wantEvents {
					t.Fatalf("%d capture events, want %d", n, wantEvents)
				}
				e.db.AssertHeldMatchesActiveHolds(t)
				e.assertTrialBalance(t)
				if n := len(e.outboxRows(t, evOverdrawn)); int64(n) != boolInt(tc.overdrawn) {
					t.Fatalf("%d account.overdrawn events, want %d: one per overdrawn answer, none for a repeat", n, boolInt(tc.overdrawn))
				}
				e.requireEventsMatchState(t)
			})
		}
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// The flag is the one decided when the clearing posted. A deposit that lands before the repeat would flip a
// recomputed flag; the repeat must still say overdrawn.
func TestCaptureHold_ReplayReturnsStoredOverdrawnAfterBalanceChanges(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100)
	e.mustPlace(t, "hold:L1", alice, "L1", 50)
	first := e.mustCapture(t, "clr:F1:1", "L1", alice, 500, 4, true)
	requireCaptured(t, first, matched, true)

	e.mustPost(t, "dep-more", "deposit_usdc", debit("deposit_usdc", 10000), credit("customer:alice", 10000))
	again := e.mustCapture(t, "clr:F1:1", "L1", alice, 500, 4, true)
	requireCaptured(t, again, matched, true)
	if a, b := first.Transaction.Id, again.Transaction.Id; a != b {
		t.Fatalf("repeat returned transaction %s, want %s", b, a)
	}
	e.requireClearings(t, 1)
	e.requireBalance(t, "customer:alice", 9600, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// A capture that waits on the hold row while another session holds it must still replay, not post a second time.
func TestCaptureHold_DuplicatesQueuedOnHoldLockPostOnce(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	ctx := ctxT(t)

	blocker, err := e.db.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Without it a failure before Commit keeps the connection, and closing the pool waits for it forever.
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, "select 1 from holds where lifecycle_id = 'L1' for update"); err != nil {
		t.Fatal(err)
	}
	const callers = 6
	results := make(chan string, callers)
	for range callers {
		go func() {
			resp, err := e.capture(ctx, "clr:F1:1", "L1", alice, 2200, 38, true)
			if err != nil {
				t.Errorf("capture: %v", err)
				results <- ""
				return
			}
			s, _ := wire(resp)
			results <- s
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for e.countWhere(t, "select count(*) from pg_stat_activity where wait_event_type = 'Lock' and query like '%holds%'") < callers {
		if time.Now().After(deadline) {
			t.Fatal("the captures never queued on the hold lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	first := <-results
	for range callers - 1 {
		if got := <-results; got != first {
			t.Fatal("queued duplicates returned different results")
		}
	}
	e.requireClearings(t, 1)
	e.requireBalance(t, "customer:alice", 7800, 0)
	if n := e.eventCount(t, "capture"); n != 1 {
		t.Fatalf("%d capture events, want 1", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// With no hold there is no hold row to queue on: duplicates all pass the pre-insert lookup, wait for the balance
// rows, and only meet the unique index afterwards. The one that inserted first answers for all of them, including
// its overdrawn flag, which a repeat that kept going on its own would recompute as true.
func TestCaptureHold_ForcePostDuplicatesQueuedOnBalanceLockReplay(t *testing.T) {
	// funds 300 leaves 100 (not overdrawn); funds 100 leaves -100, and the queued duplicates must not publish it again.
	for _, tc := range []struct {
		funds     int64
		overdrawn bool
	}{{300, false}, {100, true}} {
		t.Run(fmt.Sprintf("funds %d", tc.funds), func(t *testing.T) { forcePostDuplicatesQueuedOnBalanceLock(t, tc.funds, tc.overdrawn) })
	}
}

func forcePostDuplicatesQueuedOnBalanceLock(t *testing.T, funds int64, overdrawn bool) {
	e := newEnv(t)
	alice := e.customer(t, "alice", funds)
	ctx := ctxT(t)

	blocker, err := e.db.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Without it a failure before Commit keeps the connection, and closing the pool waits for it forever.
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, "select 1 from balances b join accounts a on a.id = b.account_id where a.code = 'network_payable' for update"); err != nil {
		t.Fatal(err)
	}
	const callers = 6
	results := make(chan *ledgerv1.CaptureHoldResponse, callers)
	for range callers {
		go func() {
			resp, err := e.capture(ctx, "clr:F1:1", "nohold", alice, 200, 4, true)
			if err != nil {
				t.Errorf("capture: %v", err)
			}
			results <- resp
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for e.countWhere(t, "select count(*) from pg_stat_activity where wait_event_type = 'Lock' and query like '%balances%'") < callers {
		if time.Now().After(deadline) {
			t.Fatal("the captures never queued on the balance lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var first string
	for range callers {
		resp := <-results
		if resp == nil {
			continue
		}
		requireCaptured(t, resp, forcePost, overdrawn)
		got, _ := wire(resp)
		if first == "" {
			first = got
		} else if got != first {
			t.Fatal("queued duplicates returned different results")
		}
	}
	e.requireClearings(t, 1)
	e.requireBalance(t, "customer:alice", funds-200, 0)
	e.assertTrialBalance(t)
	if n := len(e.outboxRows(t, evOverdrawn)); int64(n) != boolInt(overdrawn) {
		t.Fatalf("%d account.overdrawn events, want %d", n, boolInt(overdrawn))
	}
	e.requireEventsMatchState(t)
}

func TestCaptureHold_TipExceedsHold(t *testing.T) {
	t.Run("funds remain", func(t *testing.T) {
		e := newEnv(t)
		alice := e.customer(t, "alice", 10000)
		e.mustPlace(t, "hold:L1", alice, "L1", 2000)
		resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2500, 0, true)
		requireCaptured(t, resp, matched, false)
		requireHold(t, resp.Hold, captured, 2000, 0)
		e.requireBalance(t, "customer:alice", 7500, 0)
		e.db.AssertHeldMatchesActiveHolds(t)
	})
	t.Run("released hold makes the post fit", func(t *testing.T) {
		e := newEnv(t)
		alice := e.customer(t, "alice", 3000)
		e.mustPlace(t, "hold:L1", alice, "L1", 2000)
		resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2500, 0, true)
		requireCaptured(t, resp, matched, false) // posted 500, nothing held: available is positive
		e.requireBalance(t, "customer:alice", 500, 0)
	})
	t.Run("customer ends negative", func(t *testing.T) {
		e := newEnv(t)
		alice := e.customer(t, "alice", 3000)
		e.mustPlace(t, "hold:L1", alice, "L1", 2000)
		resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 3500, 0, false)
		requireCaptured(t, resp, matched, true)
		requireHold(t, resp.Hold, active, 2000, 0) // not final: the hold stays active, with nothing left to hold
		e.requireBalance(t, "customer:alice", -500, 0)
		e.db.AssertHeldMatchesActiveHolds(t)
		e.assertTrialBalance(t)
	})
	t.Run("posted stays positive but other holds make available negative", func(t *testing.T) {
		e := newEnv(t)
		alice := e.customer(t, "alice", 5000)
		e.mustPlace(t, "hold:L1", alice, "L1", 2000)
		e.mustPlace(t, "hold:L2", alice, "L2", 2800)
		resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 4000, 0, true)
		requireCaptured(t, resp, matched, true)
		e.requireBalance(t, "customer:alice", 1000, 2800)
		e.db.AssertHeldMatchesActiveHolds(t)
	})
}

// The overdrawn flag is read from the customer's balance row before the transaction row is inserted, so the
// row must be locked first: twenty force posts of 100 against 1000 leave exactly the last ten overdrawn.
func TestCaptureHold_ConcurrentOverdrawnFlagsAreExact(t *testing.T) {
	const callers = 20
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	var overdrawnCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	ctx := ctxT(t)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := e.capture(ctx, fmt.Sprintf("clr:F1:%d", i), fmt.Sprintf("L%d", i), alice, 100, 0, true)
			if err != nil {
				t.Errorf("capture %d: %v", i, err)
				return
			}
			if resp.Overdrawn {
				overdrawnCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := overdrawnCount.Load(); got != callers/2 {
		t.Fatalf("%d captures reported overdrawn, want %d", got, callers/2)
	}
	e.requireBalance(t, "customer:alice", 1000-callers*100, 0)
	e.assertTrialBalance(t)
	if got := len(e.outboxRows(t, evOverdrawn)); got != callers/2 {
		t.Fatalf("%d account.overdrawn events, want one per overdrawn answer (%d)", got, callers/2)
	}
	e.requireEventsMatchState(t)
}

func TestCaptureHold_PartialThenFinal(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 3000)

	h := e.mustCapture(t, "clr:F1:1", "L1", alice, 1000, 10, false).Hold
	requireHold(t, h, active, 3000, 2000)
	e.requireBalance(t, "customer:alice", 9000, 2000)

	h = e.mustCapture(t, "clr:F1:2", "L1", alice, 1500, 15, false).Hold
	requireHold(t, h, active, 3000, 500)
	if h.CapturedMinor != 2500 {
		t.Fatalf("captured_minor = %d, want 2500", h.CapturedMinor)
	}

	h = e.mustCapture(t, "clr:F1:3", "L1", alice, 700, 7, true).Hold // more than the 500 left: held must not go below zero
	requireHold(t, h, captured, 3000, 0)
	if h.CapturedMinor != 3200 {
		t.Fatalf("captured_minor = %d, want 3200", h.CapturedMinor)
	}
	e.requireBalance(t, "customer:alice", 6800, 0)
	e.requireClearings(t, 3)
	if n := e.eventCount(t, "capture"); n != 3 {
		t.Fatalf("%d capture events, want 3", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestCaptureHold_LateClearingAfterExpiry(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustExpire(t, afterExpiry)
	before := e.hold(t, "L1")
	requireHold(t, before, expired, 2000, 0)

	resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true)
	requireCaptured(t, resp, late, false)
	requireHold(t, resp.Hold, expired, 2000, 0)
	e.requireHoldUnchanged(t, before)
	e.requireBalance(t, "customer:alice", 7800, 0)
	e.requireBalance(t, "network_payable", 2162, 0)
	if n := e.eventCount(t, "capture"); n != 0 {
		t.Fatalf("%d capture events for a late clearing, want 0: the hold did not change", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestCaptureHold_LateClearingAfterReversal(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustRelease(t, "rev:L1:1", "L1", 0, "")
	before := e.hold(t, "L1")

	resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true)
	requireCaptured(t, resp, late, false)
	requireHold(t, resp.Hold, reversed, 2000, 0)
	e.requireHoldUnchanged(t, before)
	e.requireBalance(t, "customer:alice", 7800, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestCaptureHold_AlreadyCaptured(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true)
	before := e.hold(t, "L1")

	resp := e.mustCapture(t, "clr:F2:1", "L1", alice, 300, 5, true)
	requireCaptured(t, resp, late, false)
	requireHold(t, resp.Hold, captured, 2000, 0)
	e.requireHoldUnchanged(t, before) // captured_minor stays 2200: an over-capture is posted, not recorded on the hold
	e.requireBalance(t, "customer:alice", 7500, 0)
	e.requireClearings(t, 2)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestCaptureHold_ForcePostWhenNoHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 5000)
	resp := e.mustCapture(t, "clr:F1:1", "nohold", alice, 1200, 18, true)
	requireCaptured(t, resp, forcePost, false)
	if resp.Hold != nil {
		t.Fatalf("hold = %v, want none", resp.Hold)
	}
	e.requireBalance(t, "customer:alice", 3800, 0)
	if h, ev := e.count(t, "holds"), e.count(t, "hold_events"); h != 0 || ev != 0 {
		t.Fatalf("a force post wrote %d holds and %d events, want none", h, ev)
	}
	e.assertTrialBalance(t)
}

func TestCaptureHold_AfterTombstonePostsToRequestAccount(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustRelease(t, "rev:L1:1", "L1", 0, "") // the tombstone's account_id is the borrowed suspense account
	if h := e.hold(t, "L1"); h.AccountId == alice {
		t.Fatal("test premise: the tombstone should sit on another account")
	}
	resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true)
	requireCaptured(t, resp, late, false)
	requireEntries(t, resp.Transaction, debit("customer:alice", 2200), credit("network_payable", 2162), credit("interchange_revenue", 38))
	e.requireBalance(t, "customer:alice", 7800, 0)
	e.requireBalance(t, "suspense", 0, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestCaptureHold_AccountMismatchRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	bob := e.customer(t, "bob", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	before := e.hold(t, "L1")

	_, err := e.capture(ctxT(t), "clr:F1:1", "L1", bob, 2200, 38, true)
	requireRefusal(t, err, codes.InvalidArgument, invalidPost)
	e.requireClearings(t, 0)
	e.requireHoldUnchanged(t, before)
	e.requireBalance(t, "customer:bob", 10000, 0)
	e.requireBalance(t, "customer:alice", 10000, 2000)

	// The refusal burned nothing: the right account can use the same key.
	requireCaptured(t, e.mustCapture(t, "clr:F1:1", "L1", alice, 2200, 38, true), matched, false)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestCaptureHold_InterchangeBounds(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	for name, interchange := range map[string]int64{"negative": -1, "above the amount": 201} {
		t.Run(name, func(t *testing.T) {
			_, err := e.capture(ctxT(t), "clr:bad", "L1", alice, 200, interchange, true)
			requireRefusal(t, err, codes.InvalidArgument, invalidPost)
		})
	}
	e.requireClearings(t, 0)

	zero := e.mustCapture(t, "clr:zero", "L1", alice, 200, 0, true)
	requireEntries(t, zero.Transaction, debit("customer:alice", 200), credit("network_payable", 200)) // no zero-amount entry
	all := e.mustCapture(t, "clr:all", "L2", alice, 300, 300, true)
	requireEntries(t, all.Transaction, debit("customer:alice", 300), credit("interchange_revenue", 300))
	e.requireBalance(t, "network_payable", 200, 0)
	e.requireBalance(t, "interchange_revenue", 300, 0)
	e.assertTrialBalance(t)
}

func TestCaptureHold_RefusesBadInput(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	treasury := e.balance(t, "treasury_usdc").AccountId
	capture := func(mutate func(*ledgerv1.CaptureHoldRequest)) error {
		req := &ledgerv1.CaptureHoldRequest{
			IdempotencyKey: "clr:F1:1", LifecycleId: "L1", AccountId: alice, Amount: usd(100), InterchangeMinor: 1, Final: true, BusinessDate: "2026-12-04",
		}
		mutate(req)
		_, err := e.client.CaptureHold(ctxT(t), req)
		return err
	}
	for name, tc := range map[string]struct {
		mutate func(*ledgerv1.CaptureHoldRequest)
		code   codes.Code
		reason commonv1.Reason
	}{
		"empty key":          {func(r *ledgerv1.CaptureHoldRequest) { r.IdempotencyKey = "" }, codes.InvalidArgument, invalidPost},
		"empty lifecycle":    {func(r *ledgerv1.CaptureHoldRequest) { r.LifecycleId = "" }, codes.InvalidArgument, invalidPost},
		"NUL in lifecycle":   {func(r *ledgerv1.CaptureHoldRequest) { r.LifecycleId = "a\x00b" }, codes.InvalidArgument, invalidPost},
		"zero amount":        {func(r *ledgerv1.CaptureHoldRequest) { r.Amount = usd(0); r.InterchangeMinor = 0 }, codes.InvalidArgument, invalidPost},
		"negative amount":    {func(r *ledgerv1.CaptureHoldRequest) { r.Amount = usd(-5); r.InterchangeMinor = 0 }, codes.InvalidArgument, invalidPost},
		"no amount":          {func(r *ledgerv1.CaptureHoldRequest) { r.Amount = nil }, codes.InvalidArgument, invalidPost},
		"other currency":     {func(r *ledgerv1.CaptureHoldRequest) { r.Amount.Currency = "EUR" }, codes.InvalidArgument, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED},
		"bad business date":  {func(r *ledgerv1.CaptureHoldRequest) { r.BusinessDate = "04/12/2026" }, codes.InvalidArgument, invalidPost},
		"account not a UUID": {func(r *ledgerv1.CaptureHoldRequest) { r.AccountId = "alice" }, codes.InvalidArgument, invalidPost},
		"unknown account":    {func(r *ledgerv1.CaptureHoldRequest) { r.AccountId = "01990000-0000-7000-8000-00000000dead" }, codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND},
		"system account":     {func(r *ledgerv1.CaptureHoldRequest) { r.AccountId = treasury }, codes.InvalidArgument, invalidPost},
	} {
		t.Run(name, func(t *testing.T) { requireRefusal(t, capture(tc.mutate), tc.code, tc.reason) })
	}
	e.requireClearings(t, 0)
}

// The capture's transaction key and its hold_events key are one string in two unique indexes. A key already used
// by another kind of call is refused whole, whichever table holds it, and nothing the refused call wrote survives.
func TestCaptureHold_KeyUsedByAnotherCallIsRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	e.mustPost(t, "k:tx", "clearing", debit("customer:alice", 100), credit("network_payable", 100))
	_, err := e.capture(ctxT(t), "k:tx", "L1", alice, 200, 0, true)
	requireRefusal(t, err, codes.AlreadyExists, invalidPost)

	_, err = e.capture(ctxT(t), "hold:L1", "L1", alice, 200, 0, true) // the key of the place event
	requireRefusal(t, err, codes.AlreadyExists, invalidPost)
	e.requireClearings(t, 1)
	e.requireBalance(t, "customer:alice", 9900, 2000)
	requireHold(t, e.hold(t, "L1"), active, 2000, 2000)

	// A capture's own key reused for a different lifecycle is refused, not answered with the first capture.
	e.mustCapture(t, "clr:F1:1", "L1", alice, 200, 0, true)
	_, err = e.capture(ctxT(t), "clr:F1:1", "L2", alice, 200, 0, true)
	requireRefusal(t, err, codes.AlreadyExists, invalidPost)
	e.requireClearings(t, 2)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestPostTransaction_RefusesReservedReferenceKeys(t *testing.T) {
	e := newEnv(t)
	e.customer(t, "alice", 1000)
	_, err := e.post(ctxT(t), "k1", "clearing", reference(t, map[string]any{"ledger_match_kind": "matched"}),
		debit("customer:alice", 100), credit("network_payable", 100))
	requireRefusal(t, err, codes.InvalidArgument, invalidPost)
	e.requireClearings(t, 0)
}

func TestCaptureHold_HugeAmountsAreTypedRefusals(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	e.mustCapture(t, "clr:F1:1", "L1", alice, math.MaxInt64, 0, false)
	// network_payable would leave the int64 range.
	_, err := e.capture(ctxT(t), "clr:F1:2", "L1", alice, 1, 0, false)
	requireRefusal(t, err, codes.InvalidArgument, invalidPost)
	e.requireClearings(t, 1)

	// With network_payable drained, the hold's own captured_minor is what overflows.
	e.mustPost(t, "stl-1", "settlement", debit("network_payable", math.MaxInt64), credit("treasury_usdc", math.MaxInt64))
	_, err = e.capture(ctxT(t), "clr:F1:3", "L1", alice, 5, 0, false)
	requireRefusal(t, err, codes.InvalidArgument, invalidPost)
	e.requireClearings(t, 1)
	if n := e.eventCount(t, "capture"); n != 1 {
		t.Fatalf("%d capture events, want 1: a refused capture must leave nothing", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestExpireHolds_UsesAsOfNotNow(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	sooner := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) // after the wall clock, before as_of
	later := time.Date(2099, 12, 1, 0, 0, 0, 0, time.UTC) // after both
	e.placeExpiring(t, "hold:sooner", alice, "sooner", 100, sooner)
	e.placeExpiring(t, "hold:later", alice, "later", 100, later)

	resp := e.mustExpire(t, time.Date(2099, 6, 1, 0, 0, 0, 0, time.UTC))
	if len(resp.Holds) != 1 || resp.Holds[0].LifecycleId != "sooner" {
		t.Fatalf("expired %v, want only the hold that expires before as_of", resp.Holds)
	}
	requireHold(t, e.hold(t, "sooner"), expired, 100, 0)
	requireHold(t, e.hold(t, "later"), active, 100, 100)
	e.requireBalance(t, "customer:alice", 10000, 100)

	// The other direction: a hold whose expiry is long past the wall clock stays active while as_of is earlier.
	longAgo := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	e.placeExpiring(t, "hold:old", alice, "old", 100, longAgo)
	if got := e.mustExpire(t, longAgo.Add(-time.Hour)); len(got.Holds) != 0 {
		t.Fatalf("expired %v with as_of before the expiry", got.Holds)
	}
	requireHold(t, e.hold(t, "old"), active, 100, 100)
	if got := e.mustExpire(t, longAgo); len(got.Holds) != 1 { // expires_at <= as_of
		t.Fatalf("expired %v with as_of equal to the expiry, want 1", got.Holds)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestExpireHolds_RequiresAsOf(t *testing.T) {
	e := newEnv(t)
	for name, asOf := range map[string]*timestamppb.Timestamp{"missing": nil, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			_, err := e.client.ExpireHolds(ctxT(t), &ledgerv1.ExpireHoldsRequest{AsOf: asOf})
			requireRefusal(t, err, codes.InvalidArgument, invalidPost)
		})
	}
}

func TestExpireHolds_ReleasesHeldAndIsFinal(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 500)
	e.requireHeld(t, "customer:alice", 2500)

	resp := e.mustExpire(t, afterExpiry)
	if len(resp.Holds) != 1 {
		t.Fatalf("expired %d holds, want 1", len(resp.Holds))
	}
	requireHold(t, resp.Holds[0], expired, 2500, 0)
	e.requireBalance(t, "customer:alice", 10000, 0)
	key := fmt.Sprintf("expire:2026-12-06:%s", resp.Holds[0].Id)
	if n := e.countWhere(t, "select count(*) from hold_events where kind = 'expire' and idempotency_key = $1 and amount_minor = 2500", key); n != 1 {
		t.Fatalf("no expire event under %s", key)
	}

	if again := e.mustExpire(t, afterExpiry); len(again.Holds) != 0 {
		t.Fatalf("a second call expired %v, want nothing", again.Holds)
	}
	_, err := e.increment(ctxT(t), "inc:L1:2", "L1", 100)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	_, err = e.release(ctxT(t), "rev:L1:1", "L1", 0, "")
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	requireHold(t, e.hold(t, "L1"), expired, 2500, 0)
	e.requireBalance(t, "customer:alice", 10000, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestExpireHolds_DuplicateAndConcurrent(t *testing.T) {
	const holds = 12
	for _, mode := range []string{"duplicate", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			alice := e.customer(t, "alice", 100000)
			for i := range holds {
				e.mustPlace(t, fmt.Sprintf("hold:L%d", i), alice, fmt.Sprintf("L%d", i), 100)
			}
			ctx := ctxT(t)
			var mu sync.Mutex
			seen := map[string]int{}
			// Every call succeeds; what differs is how many holds each one expired, so the shared helper compares
			// "ok" and the effect is counted below.
			call := func() (string, error) {
				resp, err := e.expire(ctx, afterExpiry)
				if err != nil {
					return "", err
				}
				mu.Lock()
				defer mu.Unlock()
				for _, h := range resp.Holds {
					seen[h.Id]++
				}
				return "ok", nil
			}
			if mode == "duplicate" {
				idempotencytest.Duplicate(t, call)
			} else {
				idempotencytest.Concurrent(t, 8, call)
			}
			if len(seen) != holds {
				t.Fatalf("%d holds reported expired, want %d", len(seen), holds)
			}
			for id, n := range seen {
				if n != 1 {
					t.Fatalf("hold %s reported expired by %d calls, want 1", id, n)
				}
			}
			if n := e.eventCount(t, "expire"); n != holds {
				t.Fatalf("%d expire events, want %d", n, holds)
			}
			e.requireBalance(t, "customer:alice", 100000, 0)
			e.db.AssertHeldMatchesActiveHolds(t)
			if n := len(e.releases(t)); n != holds {
				t.Fatalf("%d hold.released events, want one per expired hold (%d)", n, holds)
			}
			e.requireEventsMatchState(t)
		})
	}
}

func TestExpireHolds_SkipsNonActive(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:cap", alice, "cap", 1000)
	e.mustCapture(t, "clr:F1:1", "cap", alice, 1000, 0, true)
	e.mustPlace(t, "hold:rev", alice, "rev", 1000)
	e.mustRelease(t, "rel:rev", "rev", 0, "")
	e.mustPlace(t, "hold:exp", alice, "exp", 1000)
	e.mustExpire(t, afterExpiry)
	e.mustPlace(t, "hold:live", alice, "live", 1000)
	before := map[string]*ledgerv1.Hold{"cap": e.hold(t, "cap"), "rev": e.hold(t, "rev"), "exp": e.hold(t, "exp")}

	resp := e.mustExpire(t, afterExpiry)
	if len(resp.Holds) != 1 || resp.Holds[0].LifecycleId != "live" {
		t.Fatalf("expired %v, want only the active hold", resp.Holds)
	}
	for _, h := range before {
		e.requireHoldUnchanged(t, h)
	}
	if n := e.eventCount(t, "expire"); n != 2 {
		t.Fatalf("%d expire events, want 2 (the first call's and this one's)", n)
	}
	e.requireBalance(t, "customer:alice", 9000, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// More active holds than one page: every chunk is processed, one hold per transaction.
func TestExpireHolds_ProcessesEveryChunk(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 5000)
	const holds = 1100
	_, err := e.db.Owner.Exec(ctxT(t), `
		insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
		select $1::uuid, 'bulk-' || n, 1, 1, 'active', $2 from generate_series(1, $3) n`, alice, holdExpiry.AsTime(), holds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Owner.Exec(ctxT(t), "update balances set held_minor = $2 where account_id = $1", alice, holds); err != nil {
		t.Fatal(err)
	}
	resp := e.mustExpire(t, afterExpiry)
	if len(resp.Holds) != holds {
		t.Fatalf("expired %d holds, want %d", len(resp.Holds), holds)
	}
	e.requireBalance(t, "customer:alice", 5000, 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// One hold that cannot be expired (here its held amount exceeds what its account's balance holds, so releasing it
// would break the held_minor check) must not block the holds after it.
func TestExpireHolds_OnePoisonedHoldDoesNotBlockTheRest(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	bob := e.customer(t, "bob", 10000)
	e.mustPlace(t, "hold:before", alice, "before", 100)
	_, err := e.db.Owner.Exec(ctxT(t), `
		insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
		values ($1, 'poison', 5, 5, 'active', $2)`, bob, holdExpiry.AsTime())
	if err != nil {
		t.Fatal(err)
	}
	e.mustPlace(t, "hold:after", alice, "after", 200) // uuidv7: the poisoned hold sorts between the two

	_, err = e.expire(ctxT(t), afterExpiry)
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "1 holds failed") {
		t.Fatalf("got %v, want Internal naming one failed hold", err)
	}
	requireHold(t, e.hold(t, "before"), expired, 100, 0)
	requireHold(t, e.hold(t, "after"), expired, 200, 0)
	requireHold(t, e.hold(t, "poison"), active, 5, 5)
	e.requireBalance(t, "customer:alice", 10000, 0)
	if n := e.eventCount(t, "expire"); n != 2 {
		t.Fatalf("%d expire events, want 2: the failed hold must leave none", n)
	}
	if n := len(e.releases(t)); n != 2 {
		t.Fatalf("%d hold.released events, want 2: the failed hold's event must roll back with it", n)
	}
	if _, err = e.expire(ctxT(t), afterExpiry); status.Code(err) != codes.Internal { // still failing, still reported
		t.Fatalf("repeat: got %v", err)
	}
}

// Every state a hold can end in is final: later calls are refused or leave it exactly as it was.
func TestHold_FinalStateIsFinal(t *testing.T) {
	ends := map[string]func(e *env, t *testing.T, alice string){
		"captured": func(e *env, t *testing.T, alice string) { e.mustCapture(t, "clr:F0:1", "L1", alice, 700, 7, true) },
		"reversed": func(e *env, t *testing.T, alice string) { e.mustRelease(t, "rev:L1:0", "L1", 0, "") },
		"expired":  func(e *env, t *testing.T, alice string) { e.mustExpire(t, afterExpiry) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			alice := e.customer(t, "alice", 10000)
			e.mustPlace(t, "hold:L1", alice, "L1", 1000)
			end(e, t, alice)
			before := e.hold(t, "L1")
			heldBefore := e.balance(t, "customer:alice").HeldMinor
			notActive := commonv1.Reason_REASON_HOLD_NOT_ACTIVE

			_, err := e.increment(ctxT(t), "inc:L1:1", "L1", 100)
			requireRefusal(t, err, codes.FailedPrecondition, notActive)
			_, err = e.release(ctxT(t), "rel:L1:1", "L1", 300, "")
			requireRefusal(t, err, codes.FailedPrecondition, notActive)
			_, err = e.release(ctxT(t), "rel:L1:2", "L1", 0, "")
			requireRefusal(t, err, codes.FailedPrecondition, notActive)
			// A void of an increment that never landed succeeds on any hold by design (it only leaves a tombstone event).
			e.mustRelease(t, "void:L1:9", "L1", 0, "inc:L1:9")
			if got := e.mustExpire(t, afterExpiry.Add(24*time.Hour)); len(got.Holds) != 0 {
				t.Fatalf("expire touched a final hold: %v", got.Holds)
			}
			e.requireHoldUnchanged(t, before)

			resp := e.mustCapture(t, "clr:F1:1", "L1", alice, 300, 3, true)
			requireCaptured(t, resp, late, false)
			if name == "captured" {
				requireHold(t, resp.Hold, captured, 1000, 0)
			}
			e.requireHoldUnchanged(t, before)
			if got := e.balance(t, "customer:alice").HeldMinor; got != heldBefore {
				t.Fatalf("held_minor %d -> %d across calls on a final hold", heldBefore, got)
			}
			e.db.AssertHeldMatchesActiveHolds(t)
			e.assertTrialBalance(t)
		})
	}
}

// A capture and an expiry race for one hold. The row lock decides: exactly one final state results, and the
// clearing posts once whichever wins. The capture's own answer says who won, so it is cross-checked with the row.
func TestCaptureHold_RacingExpire(t *testing.T) {
	const rounds = 40
	e := newEnv(t)
	alice := e.customer(t, "alice", 100000)
	ctx := ctxT(t)
	var matchedRounds, lateRounds int
	for round := range rounds {
		lifecycle := fmt.Sprintf("L%d", round)
		e.mustPlace(t, "hold:"+lifecycle, alice, lifecycle, 500)
		var (
			wg          sync.WaitGroup
			captureResp *ledgerv1.CaptureHoldResponse
			expResp     *ledgerv1.ExpireHoldsResponse
			capErr      error
			expErr      error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			captureResp, capErr = e.capture(ctx, "clr:"+lifecycle, lifecycle, alice, 100, 2, true)
		}()
		go func() {
			defer wg.Done()
			<-start
			expResp, expErr = e.expire(ctx, afterExpiry)
		}()
		close(start)
		wg.Wait()
		if capErr != nil || expErr != nil {
			t.Fatalf("round %d: capture %v, expire %v", round, capErr, expErr)
		}
		expiredByCall := false
		for _, h := range expResp.Holds {
			expiredByCall = expiredByCall || h.LifecycleId == lifecycle
		}
		h := e.hold(t, lifecycle)
		switch captureResp.MatchKind {
		case matched:
			matchedRounds++
			if h.Status != captured || expiredByCall {
				t.Fatalf("round %d: capture matched but hold is %s and expire reported it: %v", round, h.Status, expiredByCall)
			}
		case late:
			lateRounds++
			if h.Status != expired || !expiredByCall {
				t.Fatalf("round %d: capture was late but hold is %s and expire reported it: %v", round, h.Status, expiredByCall)
			}
		default:
			t.Fatalf("round %d: match kind %s", round, captureResp.MatchKind)
		}
		if h.HeldMinor != 0 {
			t.Fatalf("round %d: final hold still holds %d", round, h.HeldMinor)
		}
	}
	t.Logf("capture won %d rounds, expiry won %d", matchedRounds, lateRounds)
	e.requireClearings(t, rounds)
	e.requireBalance(t, "customer:alice", 100000-rounds*100, 0)
	e.requireBalance(t, "network_payable", rounds*98, 0)
	e.requireBalance(t, "interchange_revenue", rounds*2, 0)
	if n := e.eventCount(t, "capture") + e.eventCount(t, "expire"); n != rounds {
		t.Fatalf("%d capture and expire events, want one per hold (%d)", n, rounds)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
	e.requireEventsMatchState(t)
}

// The mixed-operations test of the holds file, with captures, expiry and refunds in the mix. Refunds lock
// network_payable before the customer, the order a capture must also use: they are what turns a wrong lock order
// in CaptureHold into a deadlock. Postings now move money, so the checks are the held-sum invariant, a zero trial
// balance, and each customer's posted balance equal to its credits less its debits in the entries (the replay check).
func TestHolds_ConcurrentMixedOpsWithCaptureAndExpireNoDeadlock(t *testing.T) {
	e := newEnv(t)
	names := []string{"a", "b", "c"}
	accounts := make([]string, len(names))
	for i, n := range names {
		accounts[i] = e.customer(t, n, 6000)
	}
	const lifecycles, workers, callsPerWorker = 24, 24, 30
	allowed := map[commonv1.Reason]bool{
		commonv1.Reason_REASON_INSUFFICIENT_FUNDS: true, commonv1.Reason_REASON_HOLD_NOT_ACTIVE: true,
		commonv1.Reason_REASON_HOLD_NOT_FOUND: true, commonv1.Reason_REASON_LIFECYCLE_REVERSED: true,
	}
	ctx := ctxT(t)
	var succeeded, refused, captures, expiries, refunds atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 11)) //nolint:gosec // a seeded generator keeps a failing mix reproducible
			<-start
			for range callsPerWorker {
				n := rng.IntN(lifecycles)
				lifecycle, account := fmt.Sprintf("L%d", n), accounts[n%len(accounts)]
				amount := int64(100 + rng.IntN(900))
				seq := rng.IntN(3)
				var err error
				switch rng.IntN(10) {
				case 0, 1:
					_, err = e.place(ctx, "hold:"+lifecycle, account, lifecycle, amount)
				case 2:
					_, err = e.increment(ctx, fmt.Sprintf("inc:%s:%d", lifecycle, seq), lifecycle, amount)
				case 3:
					_, err = e.release(ctx, fmt.Sprintf("rel:%s:%d", lifecycle, rng.IntN(4)), lifecycle, amount*int64(rng.IntN(2)), "")
				case 4, 5, 6:
					// The key fixes the body, so a repeated key is a true duplicate.
					clearing := int64(50 + (n*7+seq*13)%300)
					_, err = e.capture(ctx, fmt.Sprintf("clr:%s:%d", lifecycle, seq), lifecycle, account, clearing, clearing/50, seq == 2)
					if err == nil {
						captures.Add(1)
					}
				case 7:
					_, err = e.post(ctx, fmt.Sprintf("rfd:%d:%d", w, refunds.Add(1)), "refund", nil,
						debit("network_payable", amount/10), credit("customer:"+names[n%len(names)], amount/10))
				default:
					asOf := afterExpiry
					if rng.IntN(3) == 0 {
						asOf = holdExpiry.AsTime().Add(-time.Hour) // before every expiry: a no-op
					}
					_, err = e.expire(ctx, asOf)
					if err == nil {
						expiries.Add(1)
					}
				}
				switch {
				case err == nil:
					succeeded.Add(1)
				case allowed[service.ReasonOf(err)]:
					refused.Add(1)
				default:
					t.Errorf("%s: %v", lifecycle, err)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	t.Logf("%d calls succeeded (%d captures, %d expiries, %d refunds), %d refused for business reasons", succeeded.Load(), captures.Load(), expiries.Load(), refunds.Load(), refused.Load())
	if captures.Load() == 0 || expiries.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("the mix missed an outcome: %d captures, %d expiries, %d refused", captures.Load(), expiries.Load(), refused.Load())
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
	for _, n := range names {
		var fromEntries int64
		err := e.db.Owner.QueryRow(ctxT(t), `
			select coalesce(sum(case when en.direction = 'C' then en.amount_minor else -en.amount_minor end), 0)::bigint
			  from entries en join accounts a on a.id = en.account_id where a.code = $1`, "customer:"+n).Scan(&fromEntries)
		if err != nil {
			t.Fatal(err)
		}
		if b := e.balance(t, "customer:"+n); b.PostedMinor != fromEntries {
			t.Fatalf("customer:%s posted %d, but its entries add up to %d", n, b.PostedMinor, fromEntries)
		}
	}
	e.requireEventsMatchState(t)
	// Every capture that answered overdrawn published exactly one account.overdrawn; refunds and holds publish none.
	if got, want := len(e.outboxRows(t, evOverdrawn)), e.overdrawnClearings(t); got != want {
		t.Fatalf("%d account.overdrawn events, want one per overdrawn capture (%d)", got, want)
	}
}
