//go:build integration

package service_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

var holdExpiry = timestamppb.New(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

func usd(minor int64) *commonv1.Money { return &commonv1.Money{AmountMinor: minor, Currency: "USD"} }

// customer creates customer:<name> funded with minor and returns its account ID.
func (e *env) customer(t *testing.T, name string, minor int64) string {
	t.Helper()
	code := "customer:" + name
	e.mustCreate(t, code)
	if minor > 0 {
		e.mustPost(t, "fund-"+name, "deposit_usdc", debit("deposit_usdc", minor), credit(code, minor))
	}
	return e.balance(t, code).AccountId
}

func (e *env) balance(t *testing.T, code string) *ledgerv1.Balance {
	t.Helper()
	resp, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: code}})
	if err != nil {
		t.Fatalf("get balance %s: %v", code, err)
	}
	return resp.Balance
}

func (e *env) place(ctx context.Context, key, accountID, lifecycle string, minor int64) (*ledgerv1.Hold, error) {
	resp, err := e.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: key, AccountId: accountID, LifecycleId: lifecycle, Amount: usd(minor), ExpiresAt: holdExpiry,
	})
	return resp.GetHold(), err
}

func (e *env) increment(ctx context.Context, key, lifecycle string, minor int64) (*ledgerv1.Hold, error) {
	resp, err := e.client.IncrementHold(ctx, &ledgerv1.IncrementHoldRequest{IdempotencyKey: key, LifecycleId: lifecycle, Amount: usd(minor)})
	return resp.GetHold(), err
}

func (e *env) release(ctx context.Context, key, lifecycle string, minor int64, incrementKey string) (*ledgerv1.Hold, error) {
	resp, err := e.client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{
		IdempotencyKey: key, LifecycleId: lifecycle, AmountMinor: minor, IncrementKey: incrementKey,
	})
	return resp.GetHold(), err
}

func (e *env) mustPlace(t *testing.T, key, accountID, lifecycle string, minor int64) *ledgerv1.Hold {
	t.Helper()
	h, err := e.place(ctxT(t), key, accountID, lifecycle, minor)
	if err != nil {
		t.Fatalf("place %s: %v", key, err)
	}
	return h
}

func (e *env) mustIncrement(t *testing.T, key, lifecycle string, minor int64) *ledgerv1.Hold {
	t.Helper()
	h, err := e.increment(ctxT(t), key, lifecycle, minor)
	if err != nil {
		t.Fatalf("increment %s: %v", key, err)
	}
	return h
}

func (e *env) mustRelease(t *testing.T, key, lifecycle string, minor int64, incrementKey string) *ledgerv1.Hold {
	t.Helper()
	h, err := e.release(ctxT(t), key, lifecycle, minor, incrementKey)
	if err != nil {
		t.Fatalf("release %s: %v", key, err)
	}
	return h
}

func requireHold(t *testing.T, h *ledgerv1.Hold, status ledgerv1.HoldStatus, authorized, held int64) {
	t.Helper()
	if h.GetStatus() != status || h.GetAuthorizedMinor() != authorized || h.GetHeldMinor() != held {
		t.Fatalf("hold = status %s authorized %d held %d, want %s %d %d", h.GetStatus(), h.GetAuthorizedMinor(), h.GetHeldMinor(), status, authorized, held)
	}
}

func (e *env) requireHeld(t *testing.T, code string, held int64) {
	t.Helper()
	if got := e.balance(t, code).HeldMinor; got != held {
		t.Fatalf("%s held_minor = %d, want %d", code, got, held)
	}
}

func (e *env) eventCount(t *testing.T, kind string) int {
	t.Helper()
	return e.countWhere(t, "select count(*) from hold_events where kind = $1", kind)
}

func TestPlaceHold_InsufficientFunds(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)

	_, err := e.place(ctxT(t), "hold:L1", alice, "L1", 8001)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	if h, ev := e.count(t, "holds"), e.count(t, "hold_events"); h != 0 || ev != 0 {
		t.Fatalf("a refused hold left %d holds and %d events, want none", h, ev)
	}
	e.requireHeld(t, "customer:alice", 0)

	requireHold(t, e.mustPlace(t, "hold:L1", alice, "L1", 8000), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 8000, 8000)
	b := e.balance(t, "customer:alice")
	if b.PostedMinor != 8000 || b.HeldMinor != 8000 || b.AvailableMinor != 0 {
		t.Fatalf("balance = %v, want posted 8000, held 8000, available 0", b)
	}

	_, err = e.place(ctxT(t), "hold:L2", alice, "L2", 1)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	if h, ev := e.count(t, "holds"), e.count(t, "hold_events"); h != 1 || ev != 1 {
		t.Fatalf("%d holds and %d events, want 1 and 1", h, ev)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.assertTrialBalance(t)
}

func TestPlaceHold_RefusesBadInput(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	treasury := e.balance(t, "treasury_usdc").AccountId
	ctx := ctxT(t)
	place := func(mutate func(*ledgerv1.PlaceHoldRequest)) error {
		req := &ledgerv1.PlaceHoldRequest{IdempotencyKey: "hold:L1", AccountId: alice, LifecycleId: "L1", Amount: usd(100), ExpiresAt: holdExpiry}
		mutate(req)
		_, err := e.client.PlaceHold(ctx, req)
		return err
	}
	invalid := commonv1.Reason_REASON_INVALID_POSTING
	for name, tc := range map[string]struct {
		mutate func(*ledgerv1.PlaceHoldRequest)
		code   codes.Code
		reason commonv1.Reason
	}{
		"empty key":          {func(r *ledgerv1.PlaceHoldRequest) { r.IdempotencyKey = "" }, codes.InvalidArgument, invalid},
		"empty lifecycle":    {func(r *ledgerv1.PlaceHoldRequest) { r.LifecycleId = "" }, codes.InvalidArgument, invalid},
		"zero amount":        {func(r *ledgerv1.PlaceHoldRequest) { r.Amount = usd(0) }, codes.InvalidArgument, invalid},
		"negative amount":    {func(r *ledgerv1.PlaceHoldRequest) { r.Amount = usd(-5) }, codes.InvalidArgument, invalid},
		"no amount":          {func(r *ledgerv1.PlaceHoldRequest) { r.Amount = nil }, codes.InvalidArgument, invalid},
		"other currency":     {func(r *ledgerv1.PlaceHoldRequest) { r.Amount.Currency = "EUR" }, codes.InvalidArgument, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED},
		"no expiry":          {func(r *ledgerv1.PlaceHoldRequest) { r.ExpiresAt = nil }, codes.InvalidArgument, invalid},
		"account not a UUID": {func(r *ledgerv1.PlaceHoldRequest) { r.AccountId = "alice" }, codes.InvalidArgument, invalid},
		"unknown account":    {func(r *ledgerv1.PlaceHoldRequest) { r.AccountId = "01990000-0000-7000-8000-00000000dead" }, codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND},
		"system account":     {func(r *ledgerv1.PlaceHoldRequest) { r.AccountId = treasury }, codes.InvalidArgument, invalid},
	} {
		t.Run(name, func(t *testing.T) { requireRefusal(t, place(tc.mutate), tc.code, tc.reason) })
	}
	if h, ev := e.count(t, "holds"), e.count(t, "hold_events"); h != 0 || ev != 0 {
		t.Fatalf("refused calls left %d holds and %d events", h, ev)
	}
}

// Each of ten accounts has exactly 500 available and 20 callers each ask for 500 under distinct lifecycles, all
// released together, so the single-statement funds check is attacked on every account at once.
func TestPlaceHold_ConcurrentCannotOverspend(t *testing.T) {
	const accounts, contenders = 10, 20
	e := newEnv(t)
	ids := make([]string, accounts)
	for a := range accounts {
		ids[a] = e.customer(t, fmt.Sprintf("acct%d", a), 500)
	}
	var ok, insufficient [accounts]atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	ctx := ctxT(t)
	for a := range accounts {
		for i := range contenders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				lifecycle := fmt.Sprintf("L%d-%d", a, i)
				_, err := e.place(ctx, "hold:"+lifecycle, ids[a], lifecycle, 500)
				switch {
				case err == nil:
					ok[a].Add(1)
				case service.ReasonOf(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS:
					insufficient[a].Add(1)
				default:
					t.Errorf("hold %d-%d: %v", a, i, err)
				}
			}()
		}
	}
	close(start)
	wg.Wait()
	for a := range accounts {
		if ok[a].Load() != 1 || insufficient[a].Load() != contenders-1 {
			t.Errorf("account %d: %d holds succeeded and %d were refused, want 1 and %d", a, ok[a].Load(), insufficient[a].Load(), contenders-1)
		}
		e.requireHeld(t, fmt.Sprintf("customer:acct%d", a), 500)
	}
	if n := e.count(t, "holds"); n != accounts {
		t.Fatalf("%d holds stored, want %d: a refused hold must leave no row", n, accounts)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// Twenty holds of uneven amounts race for one account's funds (INV-4): held never passes posted, it equals the
// placed holds, and every refusal is one that really did not fit.
func TestPlaceHold_ConcurrentSameAccount_NeverOverdraws(t *testing.T) {
	const funds, taps = 1000, 20
	e := newEnv(t)
	alice := e.customer(t, "alice", funds)
	amount := func(i int) int64 { return int64(70 + 37*(i%7)) }
	errs := make([]error, taps)
	var wg sync.WaitGroup
	start := make(chan struct{})
	ctx := ctxT(t)
	for i := range taps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lifecycle := fmt.Sprintf("L%02d", i)
			_, errs[i] = e.place(ctx, "hold:"+lifecycle, alice, lifecycle, amount(i))
		}()
	}
	close(start)
	wg.Wait()

	var placedSum int64
	placed := 0
	for i, err := range errs {
		if err == nil {
			placed++
			placedSum += amount(i)
		}
	}
	b := e.balance(t, "customer:alice")
	if b.HeldMinor != placedSum || b.HeldMinor > b.PostedMinor || b.AvailableMinor < 0 || e.count(t, "holds") != placed {
		t.Fatalf("balance %v, placed %d holds summing %d: held must equal them and stay within posted", b, placed, placedSum)
	}
	for i, err := range errs {
		if err == nil {
			continue
		}
		// Available only falls during the burst, so a hold that fitted at its turn still fits at the end.
		if service.ReasonOf(err) != commonv1.Reason_REASON_INSUFFICIENT_FUNDS || amount(i) <= b.AvailableMinor {
			t.Errorf("hold %d of %d refused (%v) with %d available at the end", i, amount(i), err, b.AvailableMinor)
		}
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// Same-account holds queue on the balance row, so ReserveFunds is the last statement before the commit: the row is
// held for the commit alone, and the hold.placed outbox row is written before it.
func TestPlaceHold_FundsCheckIsTheLastStatementBeforeCommit(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	var log pgtest.Statements
	client := serve(t, e.db.TracedAppPool(2, &log))

	if _, err := client.PlaceHold(ctxT(t), &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: "hold:L1", AccountId: alice, LifecycleId: "L1", Amount: usd(300), ExpiresAt: holdExpiry,
	}); err != nil {
		t.Fatal(err)
	}
	if last := pgtest.BeforeCommit(log.Take()); !strings.HasPrefix(last, "-- name: ReserveFunds ") {
		t.Fatalf("the statement before the commit is %q, want ReserveFunds", last)
	}
	e.requireEventsMatchState(t)
}

func TestPlaceHold_FailedFirstRequestDoesNotBurnKey(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100)
	_, err := e.place(ctxT(t), "hold:L1", alice, "L1", 200)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	e.mustPost(t, "fund-more", "deposit_usdc", debit("deposit_usdc", 100), credit("customer:alice", 100))
	requireHold(t, e.mustPlace(t, "hold:L1", alice, "L1", 200), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 200, 200)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t) // the refused first request left no hold.placed behind
}

func TestPlaceHold_KeyAndLifecycleMismatchesAreRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "hold:L1", alice, "L1", 100)

	_, err := e.place(ctxT(t), "hold:other", alice, "L1", 100)
	requireRefusal(t, err, codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING)

	_, err = e.place(ctxT(t), "hold:L1", alice, "L2", 100)
	requireRefusal(t, err, codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING)
	if n := e.count(t, "holds"); n != 1 {
		t.Fatalf("%d holds, want 1: the second lifecycle's row must roll back with the refused call", n)
	}
	e.requireHeld(t, "customer:alice", 100)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestHoldKeys_ReusedForAnotherOperationAreRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "k1", alice, "L1", 100)

	_, err := e.release(ctxT(t), "k1", "L1", 0, "")
	requireRefusal(t, err, codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING)
	_, err = e.increment(ctxT(t), "k1", "L1", 100)
	requireRefusal(t, err, codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING)
	e.mustRelease(t, "k2", "L1", 0, "")
	_, err = e.place(ctxT(t), "k2", alice, "L1", 100)
	requireRefusal(t, err, codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestPlaceHold_DuplicateReturnsStoredHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	idempotencytest.Duplicate(t, func() (string, error) {
		h, err := e.place(ctxT(t), "hold:L1", alice, "L1", 300)
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.requirePlacedOnce(t, 300)
}

func TestPlaceHold_ConcurrentSameKeyOneEffect(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	ctx := ctxT(t)
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		h, err := e.place(ctx, "hold:L1", alice, "L1", 300)
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.requirePlacedOnce(t, 300)
	e.requireEventsMatchState(t)
}

func (e *env) requirePlacedOnce(t *testing.T, held int64) {
	t.Helper()
	if h, ev := e.count(t, "holds"), e.count(t, "hold_events"); h != 1 || ev != 1 {
		t.Fatalf("%d holds and %d events, want 1 and 1", h, ev)
	}
	e.requireHeld(t, "customer:alice", held)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementHold_AddsToTheHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	requireHold(t, e.mustIncrement(t, "inc:L1:1", "L1", 500), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2500, 2500)
	e.requireHeld(t, "customer:alice", 2500)

	_, err := e.increment(ctxT(t), "inc:none:1", "none", 100)
	requireRefusal(t, err, codes.NotFound, commonv1.Reason_REASON_HOLD_NOT_FOUND)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementHold_InsufficientFundsLeavesHoldUnchanged(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	before := e.mustPlace(t, "hold:L1", alice, "L1", 5000)

	_, err := e.increment(ctxT(t), "inc:L1:1", "L1", 3001)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)

	requireHold(t, e.hold(t, "L1"), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 5000, 5000)
	if got := e.hold(t, "L1"); got.UpdatedAt.AsTime() != before.UpdatedAt.AsTime() {
		t.Fatalf("a refused increment touched the hold: updated_at %v -> %v", before.UpdatedAt.AsTime(), got.UpdatedAt.AsTime())
	}
	e.requireHeld(t, "customer:alice", 5000)
	if n := e.eventCount(t, "increment"); n != 0 {
		t.Fatalf("%d increment events after a refused increment, want 0: the key must not be burned", n)
	}
	requireHold(t, e.mustIncrement(t, "inc:L1:1", "L1", 3000), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 8000, 8000)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// hold reads the stored hold row through ListHolds-free SQL, as the table owner.
func (e *env) hold(t *testing.T, lifecycle string) *ledgerv1.Hold {
	t.Helper()
	h := &ledgerv1.Hold{}
	var status string
	var expires, created, updated time.Time
	err := e.db.Owner.QueryRow(ctxT(t), `select id::text, account_id::text, lifecycle_id, authorized_minor, captured_minor, held_minor, status, expires_at, created_at, updated_at
		from holds where lifecycle_id = $1`, lifecycle).
		Scan(&h.Id, &h.AccountId, &h.LifecycleId, &h.AuthorizedMinor, &h.CapturedMinor, &h.HeldMinor, &status, &expires, &created, &updated)
	if err != nil {
		t.Fatalf("hold %s: %v", lifecycle, err)
	}
	h.Status = ledgerv1.HoldStatus(ledgerv1.HoldStatus_value["HOLD_STATUS_"+strings.ToUpper(status)])
	h.ExpiresAt, h.CreatedAt, h.UpdatedAt = timestamppb.New(expires), timestamppb.New(created), timestamppb.New(updated)
	return h
}

func TestIncrementHold_DuplicateReturnsStoredHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	idempotencytest.Duplicate(t, func() (string, error) {
		h, err := e.increment(ctxT(t), "inc:L1:1", "L1", 500)
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.requireHeld(t, "customer:alice", 2500)
	if n := e.eventCount(t, "increment"); n != 1 {
		t.Fatalf("%d increment events, want 1", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementHold_ConcurrentSameKeyOneEffect(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	ctx := ctxT(t)
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		h, err := e.increment(ctx, "inc:L1:1", "L1", 500)
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.requireHeld(t, "customer:alice", 2500)
	if n := e.eventCount(t, "increment"); n != 1 {
		t.Fatalf("%d increment events, want 1", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

func TestReleaseHold_BeforePlaceLeavesTombstone(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)

	tomb := e.mustRelease(t, "rev:L1:1", "L1", 0, "")
	requireHold(t, tomb, ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 0, 0)
	if n := e.eventCount(t, "reverse"); n != 1 {
		t.Fatalf("%d reverse events, want 1", n)
	}

	_, err := e.place(ctxT(t), "hold:L1", alice, "L1", 100)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	if n := e.eventCount(t, "place"); n != 0 {
		t.Fatalf("%d place events behind a tombstone, want 0", n)
	}
	e.requireHeld(t, "customer:alice", 0)
	if b := e.balance(t, "customer:alice"); b.PostedMinor != 8000 || b.AvailableMinor != 8000 {
		t.Fatalf("balance = %v, want untouched", b)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementVoid_ReleasesOnlyThatIncrement(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 500)

	h := e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")
	requireHold(t, h, ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)
	e.requireHeld(t, "customer:alice", 2000)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementVoid_ClampsToRemainingHeld(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 600)
	e.mustIncrement(t, "inc:L1:1", "L1", 500)
	e.mustRelease(t, "rel:L1:1", "L1", 1000, "") // partial: 1100 held, 1000 released, 100 left

	h := e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")
	requireHold(t, h, ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 0, 0) // the void is clamped to the 100 that remain; a void never ends the hold
	e.requireHeld(t, "customer:alice", 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestIncrementVoid_BlocksLateIncrement(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	h := e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")
	requireHold(t, h, ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)
	if n := e.eventCount(t, "tombstone"); n != 1 {
		t.Fatalf("%d tombstone events, want 1", n)
	}

	_, err := e.increment(ctxT(t), "inc:L1:1", "L1", 500)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	e.requireHeld(t, "customer:alice", 2000)
	requireHold(t, e.hold(t, "L1"), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)

	requireHold(t, e.mustIncrement(t, "inc:L1:2", "L1", 500), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2500, 2500)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// ADR 0018: a void with no hold at all moves no money and does not block a base authorization that is still on its way;
// it leaves only a pending row with the increment's tombstone.
func TestIncrementVoid_WithoutHoldDoesNotBlockTheBaseHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	outbox := e.count(t, "outbox")

	if h := e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1"); h != nil {
		t.Fatalf("got hold %v, want none", h)
	}
	if n := e.countWhere(t, "select count(*) from holds where status = 'pending' and held_minor = 0 and authorized_minor = 0"); n != 1 {
		t.Fatalf("%d pending rows, want 1", n)
	}
	if n := e.count(t, "outbox"); n != outbox {
		t.Fatalf("a void with no hold wrote %d outbox events", n-outbox)
	}
	if resp, err := e.client.ListHolds(ctxT(t), &ledgerv1.ListHoldsRequest{}); err != nil || len(resp.GetHolds()) != 0 {
		t.Fatalf("ListHolds = %v, %v; want no holds before the base hold lands", resp.GetHolds(), err)
	}
	requireHold(t, e.mustPlace(t, "hold:L1", alice, "L1", 100), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 100, 100)
	if h := e.hold(t, "L1"); h.AccountId != alice {
		t.Fatalf("the hold is on account %s, want %s", h.AccountId, alice)
	}
	e.requireHeld(t, "customer:alice", 100)
}

// A void can reach the ledger before the base hold and the increment it voids. The base authorization still lands,
// since only the increment was voided; the late increment holds nothing, and another increment still lands.
func TestReleaseHold_IncrementVoidBeforeHold_LateIncrementHoldsNothing(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)

	if h := e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1"); h != nil {
		t.Fatalf("a void with no hold answered hold %v, want none", h)
	}
	requireHold(t, e.mustPlace(t, "hold:L1", alice, "L1", 2000), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)

	_, err := e.increment(ctxT(t), "inc:L1:1", "L1", 500)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	e.requireHeld(t, "customer:alice", 2000)
	requireHold(t, e.hold(t, "L1"), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)

	requireHold(t, e.mustIncrement(t, "inc:L1:2", "L1", 500), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2500, 2500)
	e.requireHeld(t, "customer:alice", 2500)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// An increment void and then a base release, both before the base authorization: the late base hold is refused.
func TestReleaseHold_IncrementVoidThenBaseReleaseBeforeHold_LatePlaceRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")

	requireHold(t, e.mustRelease(t, "rev:L1:0", "L1", 0, ""), ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 0, 0)
	_, err := e.place(ctxT(t), "hold:L1", alice, "L1", 2000)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	_, err = e.increment(ctxT(t), "inc:L1:1", "L1", 500)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	e.requireHeld(t, "customer:alice", 0)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// INV-5: a repeated void with no hold gives the same answer, before and after the base hold lands, and a void of the
// same increment under another key releases nothing (ADR 0037).
func TestReleaseHold_IncrementVoidBeforeHold_RepeatIsIdempotent(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	ctx := ctxT(t)
	void := func(key string) func() (string, error) {
		return func() (string, error) {
			h, err := e.release(ctx, key, "L1", 0, "inc:L1:1")
			if err != nil {
				return "", err
			}
			return wire(h)
		}
	}
	idempotencytest.Duplicate(t, void("void:L1:1"))
	idempotencytest.Duplicate(t, void("void:L1:other"))
	if n := e.countWhere(t, "select count(*) from holds where lifecycle_id = 'L1' and status = 'pending'"); n != 1 || e.count(t, "holds") != 1 {
		t.Fatalf("%d pending rows for L1 of %d holds rows, want the one", n, e.count(t, "holds"))
	}
	if n := e.countWhere(t, "select count(*) from hold_events where voids_key = 'inc:L1:1' and idempotency_key = 'void:L1:1'"); n != 1 {
		t.Fatalf("the first void carries %d voids_key rows, want 1", n)
	}
	if n := e.eventCount(t, "tombstone"); n != 1 {
		t.Fatalf("%d tombstone events before the hold, want 1", n)
	}

	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	active := ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
	requireHold(t, e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	requireHold(t, e.mustRelease(t, "void:L1:late", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	requireHold(t, e.mustRelease(t, "void:L1:1", "L1", 0, ""), active, 2000, 2000) // the key replays, it is not a full release

	if n := e.countWhere(t, "select count(*) from hold_events where voids_key is not null"); n != 1 {
		t.Fatalf("%d rows carry voids_key, want 1", n)
	}
	if n := e.eventCount(t, "tombstone"); n != 1 {
		t.Fatalf("%d tombstone events, want 1", n)
	}
	e.requireHeld(t, "customer:alice", 2000)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// The void races the base hold and its increment: whichever lands first, the increment's money is never left held,
// and the base hold always is.
func TestReleaseHold_IncrementVoidRacesIncrement_OneOutcome(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100000)
	ctx := ctxT(t)
	const rounds = 30
	for round := range rounds {
		lifecycle := fmt.Sprintf("L%d", round)
		incKey := "inc:" + lifecycle + ":1"
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.place(ctx, "hold:"+lifecycle, alice, lifecycle, 1000); err != nil {
				t.Errorf("place %s: %v", lifecycle, err)
				return
			}
			if _, err := e.increment(ctx, incKey, lifecycle, 400); err != nil && service.ReasonOf(err) != commonv1.Reason_REASON_LIFECYCLE_REVERSED {
				t.Errorf("increment %s: %v", lifecycle, err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.release(ctx, "void:"+lifecycle, lifecycle, 0, incKey); err != nil {
				t.Errorf("void %s: %v", lifecycle, err)
			}
		}()
		close(start)
		wg.Wait()
		requireHold(t, e.hold(t, lifecycle), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 1000, 1000)
	}
	e.requireHeld(t, "customer:alice", rounds*1000)

	// Many voids of one increment with no hold, each under its own key: one records the void, every reply is the same.
	var next atomic.Int32
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		h, err := e.release(ctx, fmt.Sprintf("void:LC:k%d", next.Add(1)), "LC", 0, "inc:LC:1")
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.mustPlace(t, "hold:LC", alice, "LC", 1000)
	_, err := e.increment(ctx, "inc:LC:1", "LC", 400)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)
	if n := e.countWhere(t, "select count(*) from hold_events he join holds h on h.id = he.hold_id where h.lifecycle_id = 'LC' and he.voids_key is not null"); n != 1 {
		t.Fatalf("%d rows carry voids_key, want 1", n)
	}
	e.requireHeld(t, "customer:alice", (rounds+1)*1000)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

func TestIncrementVoid_NamingANonIncrementIsRefused(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	_, err := e.release(ctxT(t), "void:L1:1", "L1", 0, "hold:L1")
	requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
	e.requireHeld(t, "customer:alice", 2000)
}

func TestIncrementVoid_OnAReleasedHoldIsNotActive(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 500)
	e.mustRelease(t, "rev:L1:1", "L1", 0, "")
	_, err := e.release(ctxT(t), "void:L1:1", "L1", 0, "inc:L1:1")
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestReleaseHold_PartialKeepsHoldActive(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	requireHold(t, e.mustRelease(t, "rev:L1:1", "L1", 700, ""), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 1300, 1300)
	e.requireHeld(t, "customer:alice", 1300)
	requireHold(t, e.mustIncrement(t, "inc:L1:1", "L1", 200), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 1500, 1500)
	// A request above what remains releases what remains and ends the hold.
	requireHold(t, e.mustRelease(t, "rev:L1:2", "L1", 99999, ""), ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 1500, 0)
	e.requireHeld(t, "customer:alice", 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestReleaseHold_FullIsFinal(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	requireHold(t, e.mustRelease(t, "rev:L1:1", "L1", 0, ""), ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 2000, 0)
	e.requireHeld(t, "customer:alice", 0)

	_, err := e.increment(ctxT(t), "inc:L1:1", "L1", 100)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	_, err = e.release(ctxT(t), "rev:L1:2", "L1", 0, "")
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE)
	_, err = e.place(ctxT(t), "hold:retry", alice, "L1", 100) // a different key: a repeat of the first key replays instead
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED)

	requireHold(t, e.hold(t, "L1"), ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 2000, 0)
	e.requireHeld(t, "customer:alice", 0)
	e.db.AssertHeldMatchesActiveHolds(t)
}

func TestGetBalance_ShowsHeldAndAvailable(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)

	b := e.balance(t, "customer:alice")
	if b.PostedMinor != 10000 || b.HeldMinor != 2000 || b.AvailableMinor != 8000 {
		t.Fatalf("balance = %v, want posted 10000, held 2000, available 8000", b)
	}
	byID, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: alice}})
	if err != nil || byID.Balance.AvailableMinor != 8000 {
		t.Fatalf("by ID: %v, %v", byID, err)
	}

	// A clearing is not funds-checked, so available goes negative and is reported as such.
	e.mustPost(t, "clr-1", "clearing", debit("customer:alice", 10500), credit("network_payable", 10400), credit("interchange_revenue", 100))
	b = e.balance(t, "customer:alice")
	if b.PostedMinor != -500 || b.HeldMinor != 2000 || b.AvailableMinor != -2500 {
		t.Fatalf("balance = %v, want posted -500, held 2000, available -2500", b)
	}
	_, err = e.place(ctxT(t), "hold:L2", alice, "L2", 1)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
}

func TestReleaseHold_DuplicateReturnsStoredHold(t *testing.T) {
	for name, tc := range map[string]struct {
		setup  func(e *env, t *testing.T, alice string)
		call   func(e *env, t *testing.T) (*ledgerv1.Hold, error)
		held   int64
		events int // reverse and tombstone rows the one effect writes
	}{
		"full release": {
			setup:  func(e *env, t *testing.T, alice string) { e.mustPlace(t, "hold:L1", alice, "L1", 2000) },
			call:   func(e *env, t *testing.T) (*ledgerv1.Hold, error) { return e.release(ctxT(t), "rev:L1:1", "L1", 0, "") },
			held:   0,
			events: 1,
		},
		"partial release": {
			setup: func(e *env, t *testing.T, alice string) { e.mustPlace(t, "hold:L1", alice, "L1", 2000) },
			call: func(e *env, t *testing.T) (*ledgerv1.Hold, error) {
				return e.release(ctxT(t), "rev:L1:1", "L1", 700, "")
			},
			held:   1300,
			events: 1,
		},
		"tombstone for a missing hold": {
			setup:  func(e *env, t *testing.T, alice string) {},
			call:   func(e *env, t *testing.T) (*ledgerv1.Hold, error) { return e.release(ctxT(t), "rev:L1:1", "L1", 0, "") },
			held:   0,
			events: 1,
		},
		"void of an applied increment": {
			setup: func(e *env, t *testing.T, alice string) {
				e.mustPlace(t, "hold:L1", alice, "L1", 2000)
				e.mustIncrement(t, "inc:L1:1", "L1", 500)
			},
			call: func(e *env, t *testing.T) (*ledgerv1.Hold, error) {
				return e.release(ctxT(t), "void:L1:1", "L1", 0, "inc:L1:1")
			},
			held:   2000,
			events: 1,
		},
		"void of an increment that never landed": {
			setup: func(e *env, t *testing.T, alice string) { e.mustPlace(t, "hold:L1", alice, "L1", 2000) },
			call: func(e *env, t *testing.T) (*ledgerv1.Hold, error) {
				return e.release(ctxT(t), "void:L1:1", "L1", 0, "inc:L1:1")
			},
			held:   2000,
			events: 2, // the void's own reverse row and the tombstone under the increment's key
		},
		"second void of an increment already voided under another key": {
			setup: func(e *env, t *testing.T, alice string) {
				e.mustPlace(t, "hold:L1", alice, "L1", 2000)
				e.mustIncrement(t, "inc:L1:1", "L1", 500)
				e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")
			},
			call: func(e *env, t *testing.T) (*ledgerv1.Hold, error) {
				return e.release(ctxT(t), "void:L1:2", "L1", 0, "inc:L1:1")
			},
			held:   2000,
			events: 2,
		},
	} {
		for _, mode := range []string{"duplicate", "concurrent"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				e := newEnv(t)
				alice := e.customer(t, "alice", 8000)
				tc.setup(e, t, alice)
				call := func() (string, error) {
					h, err := tc.call(e, t)
					if err != nil {
						return "", err
					}
					return wire(h)
				}
				if mode == "duplicate" {
					idempotencytest.Duplicate(t, call)
				} else {
					idempotencytest.Concurrent(t, 20, call)
				}
				e.requireHeld(t, "customer:alice", tc.held)
				if n := e.countWhere(t, "select count(*) from hold_events where kind in ('reverse', 'tombstone')"); n != tc.events {
					t.Fatalf("%d reverse or tombstone events, want %d", n, tc.events)
				}
				e.db.AssertHeldMatchesActiveHolds(t)
				e.requireEventsMatchState(t)
			})
		}
	}
}

// Whichever of a PlaceHold and the release of the same lifecycle commits first, the other must see it: the
// hold ends reversed with nothing held, never active with funds reserved for a cancelled authorization.
func TestReleaseHold_RacingPlaceHoldEndsReversed(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100000)
	ctx := ctxT(t)
	for round := range 30 {
		lifecycle := fmt.Sprintf("L%d", round)
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.place(ctx, "hold:"+lifecycle, alice, lifecycle, 500); err != nil && service.ReasonOf(err) != commonv1.Reason_REASON_LIFECYCLE_REVERSED {
				t.Errorf("place %s: %v", lifecycle, err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.release(ctx, "rev:"+lifecycle, lifecycle, 0, ""); err != nil {
				t.Errorf("release %s: %v", lifecycle, err)
			}
		}()
		close(start)
		wg.Wait()
		h := e.hold(t, lifecycle)
		requireHold(t, h, ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, h.AuthorizedMinor, 0)
	}
	e.requireHeld(t, "customer:alice", 0)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// The same race for one increment: the void and the late increment may land in either order, and the increment's
// money must end up released exactly once either way.
func TestIncrementVoid_RacingIncrementNeverLeavesItsMoneyHeld(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 100000)
	ctx := ctxT(t)
	for round := range 30 {
		lifecycle := fmt.Sprintf("L%d", round)
		e.mustPlace(t, "hold:"+lifecycle, alice, lifecycle, 1000)
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.increment(ctx, "inc:"+lifecycle+":1", lifecycle, 400); err != nil && service.ReasonOf(err) != commonv1.Reason_REASON_LIFECYCLE_REVERSED {
				t.Errorf("increment %s: %v", lifecycle, err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.release(ctx, "void:"+lifecycle, lifecycle, 0, "inc:"+lifecycle+":1"); err != nil {
				t.Errorf("void %s: %v", lifecycle, err)
			}
		}()
		close(start)
		wg.Wait()
		requireHold(t, e.hold(t, lifecycle), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 1000, 1000)
	}
	e.requireHeld(t, "customer:alice", 30*1000)
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// Several hundred mixed calls against three accounts and a small pool of lifecycles, so every operation
// collides with others on the same hold and the same balance row. A deadlock or serialization failure surfaces
// as codes.Aborted (the service logs the cause), so only business refusals count as acceptable.
func TestHolds_ConcurrentMixedOpsNoDeadlock(t *testing.T) {
	e := newEnv(t)
	accounts := []string{e.customer(t, "a", 6000), e.customer(t, "b", 6000), e.customer(t, "c", 6000)}
	const lifecycles, workers, callsPerWorker = 24, 24, 25
	allowed := map[commonv1.Reason]bool{
		commonv1.Reason_REASON_INSUFFICIENT_FUNDS: true, commonv1.Reason_REASON_HOLD_NOT_ACTIVE: true,
		commonv1.Reason_REASON_HOLD_NOT_FOUND: true, commonv1.Reason_REASON_LIFECYCLE_REVERSED: true,
	}
	ctx := ctxT(t)
	var succeeded, refused atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 7)) //nolint:gosec // a seeded generator keeps a failing mix reproducible
			<-start
			for range callsPerWorker {
				n := rng.IntN(lifecycles)
				lifecycle, account := fmt.Sprintf("L%d", n), accounts[n%len(accounts)]
				amount := int64(100 + rng.IntN(900))
				seq := rng.IntN(3)
				var err error
				switch rng.IntN(5) {
				case 0, 1:
					_, err = e.place(ctx, "hold:"+lifecycle, account, lifecycle, amount)
				case 2:
					_, err = e.increment(ctx, fmt.Sprintf("inc:%s:%d", lifecycle, seq), lifecycle, amount)
				case 3:
					_, err = e.release(ctx, fmt.Sprintf("void:%s:%d", lifecycle, seq), lifecycle, 0, fmt.Sprintf("inc:%s:%d", lifecycle, seq))
				default:
					_, err = e.release(ctx, fmt.Sprintf("rel:%s:%d", lifecycle, rng.IntN(4)), lifecycle, amount*int64(rng.IntN(2)), "")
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
	t.Logf("%d calls succeeded, %d refused for business reasons", succeeded.Load(), refused.Load())
	if succeeded.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("the mix exercised only one outcome (%d succeeded, %d refused)", succeeded.Load(), refused.Load())
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	for _, code := range []string{"customer:a", "customer:b", "customer:c"} {
		if b := e.balance(t, code); b.PostedMinor != 6000 || b.HeldMinor > b.PostedMinor {
			t.Fatalf("%s balance = %v: holds must not move posted money or reserve more than it's worth", code, b)
		}
	}
	e.assertTrialBalance(t)
	e.requireEventsMatchState(t)
}

// Ten accounts each have 1000 posted and five base holds of 20, so 900 is available and three increments of 300
// fit. Twenty callers per account use distinct keys and spread over the five holds, so increments race both on
// one hold row (which serialises them) and across holds on one balance row (which only the conditional
// UPDATE protects).
func TestIncrementHold_ConcurrentCannotOverspend(t *testing.T) {
	const accounts, holds, contenders = 10, 5, 20
	e := newEnv(t)
	lifecycle := func(a, h int) string { return fmt.Sprintf("B%d-%d", a, h) }
	for a := range accounts {
		id := e.customer(t, fmt.Sprintf("acct%d", a), 1000)
		for h := range holds {
			e.mustPlace(t, "hold:"+lifecycle(a, h), id, lifecycle(a, h), 20)
		}
	}
	var ok, insufficient [accounts]atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	ctx := ctxT(t)
	for a := range accounts {
		for i := range contenders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := e.increment(ctx, fmt.Sprintf("inc:%s:%d", lifecycle(a, i%holds), i), lifecycle(a, i%holds), 300)
				switch {
				case err == nil:
					ok[a].Add(1)
				case service.ReasonOf(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS:
					insufficient[a].Add(1)
				default:
					t.Errorf("increment %d-%d: %v", a, i, err)
				}
			}()
		}
	}
	close(start)
	wg.Wait()
	for a := range accounts {
		if ok[a].Load() != 3 || insufficient[a].Load() != contenders-3 {
			t.Errorf("account %d: %d increments succeeded and %d were refused, want 3 and %d", a, ok[a].Load(), insufficient[a].Load(), contenders-3)
		}
		if b := e.balance(t, fmt.Sprintf("customer:acct%d", a)); b.HeldMinor != 1000 || b.HeldMinor > b.PostedMinor {
			t.Errorf("account %d: held %d with posted %d, want held 1000 and never above posted", a, b.HeldMinor, b.PostedMinor)
		}
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// A void that never found its increment records the void's own key too, so reusing that key as a plain
// release replays the void instead of releasing the whole hold.
func TestReleaseHold_VoidKeyReuseReplaysAfterTombstoneVoid(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustRelease(t, "void:L1:1", "L1", 0, "inc:L1:1")

	h := e.mustRelease(t, "void:L1:1", "L1", 0, "")
	requireHold(t, h, ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)
	e.requireHeld(t, "customer:alice", 2000)

	// The same holds when the increment was already voided under another key.
	e.mustRelease(t, "void:L1:2", "L1", 0, "inc:L1:1")
	requireHold(t, e.mustRelease(t, "void:L1:2", "L1", 0, ""), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)
	e.db.AssertHeldMatchesActiveHolds(t)
}

// ADR 0037: an increment is voided once per hold, whatever release key the void arrives with.
func TestReleaseHold_IncrementVoidedTwiceDifferentKeys_ReleasesOnce(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 300)

	active := ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
	requireHold(t, e.mustRelease(t, "void:A", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	requireHold(t, e.mustRelease(t, "void:B", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	e.requireHeld(t, "customer:alice", 2000)

	requireHold(t, e.mustRelease(t, "void:A", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	requireHold(t, e.mustRelease(t, "void:B", "L1", 0, "inc:L1:1"), active, 2000, 2000)
	requireHold(t, e.mustRelease(t, "void:B", "L1", 0, ""), active, 2000, 2000) // the key replays, it is not a full release

	requireHold(t, e.mustIncrement(t, "inc:L1:2", "L1", 300), active, 2300, 2300)
	requireHold(t, e.mustRelease(t, "void:C", "L1", 0, "inc:L1:1"), active, 2300, 2300)
	requireHold(t, e.mustRelease(t, "void:D", "L1", 0, "inc:L1:2"), active, 2000, 2000)

	released := e.outboxRows(t, evHoldReleased)
	if len(released) != 2 {
		t.Fatalf("%d hold.released events, want 2", len(released))
	}
	for _, r := range released {
		if got := unpack(t, r, &eventsv1.HoldReleased{}).ReleasedMinor; got != 300 {
			t.Fatalf("a hold.released event frees %d, want 300", got)
		}
	}
	if n := e.countWhere(t, "select count(*) from hold_events where voids_key is not null"); n != 2 {
		t.Fatalf("%d rows carry voids_key, want 2", n)
	}
	if n := e.countWhere(t, "select coalesce(sum(amount_minor), 0)::bigint from hold_events where kind = 'reverse'"); n != 600 {
		t.Fatalf("reverse rows add up to %d, want 600", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

func TestReleaseHold_IncrementVoidedTwiceOnAnEndedHold(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 300)
	e.mustRelease(t, "void:A", "L1", 0, "inc:L1:1")
	e.mustRelease(t, "rev:L1:1", "L1", 0, "")
	before := len(e.outboxRows(t, evHoldReleased))

	requireHold(t, e.mustRelease(t, "void:B", "L1", 0, "inc:L1:1"), ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 2000, 0)
	e.requireHeld(t, "customer:alice", 0)
	if after := len(e.outboxRows(t, evHoldReleased)); after != before {
		t.Fatalf("a second void on an ended hold wrote %d hold.released events", after-before)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

// Every call voids the same increment under its own key: one releases the 300, the others change nothing.
func TestReleaseHold_IncrementVoid_Concurrent(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 8000)
	e.mustPlace(t, "hold:L1", alice, "L1", 2000)
	e.mustIncrement(t, "inc:L1:1", "L1", 300)
	ctx := ctxT(t)
	var next atomic.Int32
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		h, err := e.release(ctx, fmt.Sprintf("void:L1:k%d", next.Add(1)), "L1", 0, "inc:L1:1")
		if err != nil {
			return "", err
		}
		return wire(h)
	})
	e.requireHeld(t, "customer:alice", 2000)
	requireHold(t, e.hold(t, "L1"), ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, 2000, 2000)
	if n := e.countWhere(t, "select count(*) from hold_events where kind = 'reverse'"); n != 20 {
		t.Fatalf("%d reverse rows, want 20", n)
	}
	if n := e.countWhere(t, "select coalesce(sum(amount_minor), 0)::bigint from hold_events where kind = 'reverse'"); n != 300 {
		t.Fatalf("reverse rows add up to %d, want 300", n)
	}
	if n := e.countWhere(t, "select count(*) from hold_events where voids_key is not null"); n != 1 {
		t.Fatalf("%d rows carry voids_key, want 1", n)
	}
	if n := len(e.outboxRows(t, evHoldReleased)); n != 1 {
		t.Fatalf("%d hold.released events, want 1", n)
	}
	e.db.AssertHeldMatchesActiveHolds(t)
	e.requireEventsMatchState(t)
}

func TestHoldCalls_RefuseOversizedAndNULText(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	for name, bad := range map[string]string{"too long": strings.Repeat("x", 3000), "NUL byte": "a\x00b"} {
		t.Run(name, func(t *testing.T) {
			_, err := e.place(ctxT(t), "hold:"+bad, alice, "L1", 100)
			requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
			_, err = e.release(ctxT(t), "rev:L1", bad, 0, "")
			requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
			_, err = e.post(ctxT(t), bad, "capital", nil, debit("treasury_usdc", 100), credit("equity_capital", 100))
			requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
			_, err = e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: "customer:" + bad})
			requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
		})
	}
}

// The chaos tests' crash hook runs once a hold's transaction has committed and before the reply: inside it the hold is
// already visible to another connection. A refused PlaceHold never reaches it.
func TestPlaceHold_AfterPlaceHoldHook_RunsAfterCommitOnly(t *testing.T) {
	type call struct {
		lifecycle string
		active    int // the lifecycle's active holds another connection sees from inside the hook
	}
	d := ledgertest.New(t)
	l := service.New(d.App)
	calls := make(chan call, 4) // the hook runs on the server's goroutine
	l.AfterPlaceHold = func(lifecycleID string) {
		c := call{lifecycle: lifecycleID}
		if err := d.Owner.QueryRow(context.Background(), "select count(*) from holds where lifecycle_id = $1 and status = 'active'", lifecycleID).Scan(&c.active); err != nil {
			t.Errorf("read the hold from the hook: %v", err)
		}
		calls <- c
	}
	e := &env{db: d, client: serveLedger(t, l)}
	alice := e.customer(t, "alice", 500)

	_, err := e.place(ctxT(t), "hold:L1", alice, "L1", 501)
	requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	if n := len(calls); n != 0 {
		t.Fatalf("the hook ran %d times for a refused hold, want never", n)
	}
	e.mustPlace(t, "hold:L2", alice, "L2", 500)
	if n := len(calls); n != 1 {
		t.Fatalf("the hook ran %d times for one placed hold, want once", n)
	}
	if c := <-calls; c.lifecycle != "L2" || c.active != 1 {
		t.Fatalf("hook call %+v, want L2 with its hold already committed", c)
	}
}
