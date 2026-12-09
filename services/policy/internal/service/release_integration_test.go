//go:build integration

package service_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
)

func TestRelease_Twice_NoOp(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))

	first, err := e.release("L1", "000001")
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.release("L1", "000001")
	if err != nil {
		t.Fatal(err)
	}

	if first.ReleasedMinor != 500 || second.ReleasedMinor != 0 {
		t.Fatalf("released %d then %d, want 500 then 0", first.ReleasedMinor, second.ReleasedMinor)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "released" || open != 0 || e.d.Used(s.ID) != 0 {
		t.Fatalf("reservation %s with %d open, counter %d; want released, 0, 0", status, open, e.d.Used(s.ID))
	}
}

func TestRelease_IncrementOnly_ReleasesThatIncrement(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))
	e.mustAuthorize(tap(s, "L1", "000002", 200))

	if _, err := e.release("L1", "000002"); err != nil {
		t.Fatal(err)
	}

	if status, open := e.d.Reservation("L1", "000001"); status != "reserved" || open != 500 {
		t.Fatalf("base reservation = %s with %d open, want it untouched", status, open)
	}
	if status, _ := e.d.Reservation("L1", "000002"); status != "released" || e.d.Used(s.ID) != 500 {
		t.Fatalf("increment %s, counter %d; want released and 500", status, e.d.Used(s.ID))
	}
}

func TestRelease_Duplicate(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))
	e.mustAuthorize(tap(s, "L2", "000001", 300))

	idempotencytest.Duplicate(t, func() (string, error) {
		_, err := e.release("L1", "000001")
		return "released", err
	})

	if e.d.Used(s.ID) != 300 {
		t.Fatalf("counter = %d, want 300: the first reservation is lowered once", e.d.Used(s.ID))
	}
}

func TestRelease_Concurrent(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))
	e.mustAuthorize(tap(s, "L2", "000001", 300))

	idempotencytest.Concurrent(t, 20, func() (string, error) {
		_, err := e.release("L1", "000001")
		return "released", err
	})

	if e.d.Used(s.ID) != 300 {
		t.Fatalf("counter = %d, want 300: the first reservation is lowered once", e.d.Used(s.ID))
	}
}

func TestRelease_UnknownReservation_LeavesTombstoneAndCounterUntouched(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))

	resp, err := e.release("NOPE", "000001")

	if err != nil || resp.ReleasedMinor != 0 || e.d.Used(s.ID) != 500 {
		t.Fatalf("resp %v, err %v, counter %d; want 0 released, no error and the counter untouched", resp, err, e.d.Used(s.ID))
	}
	if status, open := e.d.Reservation("NOPE", "000001"); status != "released" || open != 0 {
		t.Fatalf("reservation %s with %d open; want the released tombstone", status, open)
	}
}

func TestRelease_InvalidRequest(t *testing.T) {
	e := newEnv(t)
	for name, req := range map[string]*policyv1.ReleaseRequest{
		"empty stan":      {LifecycleId: "L1"},
		"short stan":      {LifecycleId: "L1", Stan: "1"},
		"empty lifecycle": {Stan: "000001"},
		"long lifecycle":  {LifecycleId: strings.Repeat("L", 65), Stan: "000001"},
	} {
		if _, err := e.client.Release(ctxT(t), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestRelease_ConcurrentWithUnkeyedHoldReleased_NonFirstRow_OneEffectNoDeadlock(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	for round := range 50 {
		lifecycle := fmt.Sprintf("L%02d", round)
		for _, stan := range []string{"000001", "000002", "000003"} {
			e.d.Reserve(s.ID, lifecycle, stan, 100)
		}
		direct := []string{"000002", "000003"}[round%2]

		errs := together(
			func() error { return e.events.Handle(ctxT(t), releaseEvent(t, lifecycle, 300)) },
			func() error { _, err := e.release(lifecycle, direct); return err },
		)

		for _, err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v (code %s): the two routes must not deadlock or abort", round, err, status.Code(err))
			}
		}
		if used := e.d.Used(s.ID); used != 0 {
			t.Fatalf("round %d: counter = %d, want 0: each of the three rows is released once", round, used)
		}
	}
	if n := e.d.Count(`select count(*) from reservations where status <> 'released'`); n != 0 {
		t.Fatalf("%d reservations are not released", n)
	}
}

func TestPolicy_SubaccountUpdated_V2AgainstV3_ConcurrentEndsAtV3(t *testing.T) {
	e := newEnv(t)
	for round := range 50 {
		subID, account, ledger := uuid.NewString(), uuid.NewString(), uuid.NewString()
		state := func(version, perTxn int64) *eventsv1.SubaccountState {
			return &eventsv1.SubaccountState{
				SubaccountId: subID, AccountId: account, LedgerAccountId: ledger, Status: "active", PerTxnLimitMinor: perTxn,
				DailyLimitMinor: 90000, Version: version, ExpiresAt: timestamppb.New(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)),
			}
		}
		if err := e.events.Handle(ctxT(t), newEvent(t, "subaccount.created", &eventsv1.SubaccountCreated{Subaccount: state(1, 1000)})); err != nil {
			t.Fatal(err)
		}
		v2 := func() error {
			return e.events.Handle(ctxT(t), newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: state(2, 2000)}))
		}
		v3 := func() error {
			return e.events.Handle(ctxT(t), newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: state(3, 3000)}))
		}
		fns := []func() error{v2, v3}
		if round%2 == 1 {
			fns = []func() error{v3, v2}
		}

		for _, err := range together(fns...) {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}

		var version, perTxn int64
		if err := e.d.Owner.QueryRow(ctxT(t), `select version, per_txn_limit_minor from spenders where source_id = $1`, subID).Scan(&version, &perTxn); err != nil {
			t.Fatal(err)
		}
		if version != 3 || perTxn != 3000 {
			t.Fatalf("round %d: version %d with per-transaction limit %d, want version 3 with v3's 3000", round, version, perTxn)
		}
	}
}

func TestRelease_OverlappingAnAuthorizeInFlight_ReleasesTheCommittedReservation(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	ctx := ctxT(t)
	// An Authorize that holds the (lifecycle, stan) claim and has reserved, but has not committed yet.
	tx, err := e.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`select pg_advisory_xact_lock(hashtextextended($1::text || ':' || $2::text, 0))`, []any{"L1", "000001"}},
		{`insert into limit_usage (spender_id, usage_date, used_minor) values ($1, $2, 500)`, []any{s.ID, policytest.Day}},
		{`insert into reservations (spender_id, lifecycle_id, stan, amount_minor, open_minor, usage_date) values ($1, 'L1', '000001', 500, 500, $2)`, []any{s.ID, policytest.Day}},
	} {
		if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	type result struct {
		resp *policyv1.ReleaseResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := e.release("L1", "000001")
		done <- result{resp, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("Release returned (%v, %v) while the Authorize was uncommitted; it must wait for the claim", r.resp, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	r := <-done
	if r.err != nil || r.resp.ReleasedMinor != 500 {
		t.Fatalf("release = %v, %v; want the 500 the Authorize committed", r.resp, r.err)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "released" || open != 0 || e.d.Used(s.ID) != 0 {
		t.Fatalf("reservation %s with %d open, counter %d; want released, 0, 0", status, open, e.d.Used(s.ID))
	}
}

func TestStuckReservations_CountsOnlyOldReserved(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.clock.Set(time.Now())
	for _, stan := range []string{"000001", "000002", "000003"} {
		e.mustAuthorize(tap(s, "L1", stan, 100))
	}
	if _, err := e.release("L1", "000003"); err != nil {
		t.Fatal(err)
	}
	e.d.AgeReservation("L1", "000001", 10*time.Minute) // old and open: counted
	e.d.AgeReservation("L1", "000003", 10*time.Minute) // old but released: not counted
	// 000002 is open and new: not counted

	if got := e.stuckReservations(5 * time.Minute); got != 1 {
		t.Fatalf("stuck reservations = %d, want 1", got)
	}
}

// stuckReservations reads drizzle_policy_stuck_reservations once, for reservations open longer than after.
func (e *env) stuckReservations(after time.Duration) int64 {
	e.t.Helper()
	reader := sdkmetric.NewManualReader()
	if err := e.policy.RegisterStuckGauge(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), after); err != nil {
		e.t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctxT(e.t), &rm); err != nil {
		e.t.Fatal(err)
	}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "drizzle_policy_stuck_reservations" {
			return m.Data.(metricdata.Gauge[int64]).DataPoints[0].Value
		}
	}
	e.t.Fatal("drizzle_policy_stuck_reservations was not reported")
	return 0
}

// A Release that overtakes its Authorize leaves a tombstone, so the late Authorize is a stored 05 decline that reserves
// nothing. Without it the late Authorize reserved and nothing ever released the row.
func TestRelease_BeforeAuthorize_LateAuthorizeHoldsNothing(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})

	released, err := e.release("L1", "000001")
	if err != nil || released.ReleasedMinor != 0 {
		t.Fatalf("release = %v, %v; want 0 released and no error", released, err)
	}
	resp := e.mustAuthorize(tap(s, "L1", "000001", 500))

	if resp.Approved || resp.Reason != commonv1.Reason_REASON_LIFECYCLE_REVERSED {
		t.Fatalf("late authorize = approved %v, reason %s; want a LIFECYCLE_REVERSED decline", resp.Approved, resp.Reason)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "released" || open != 0 || e.d.Used(s.ID) != 0 {
		t.Fatalf("reservation %s with %d open, counter %d; want the released tombstone, 0, 0", status, open, e.d.Used(s.ID))
	}
	if rules := e.decision(resp.DecisionId).RuleResults; len(rules) != 1 || rules[0].Rule != "not_released" || rules[0].Passed {
		t.Fatalf("rule results %v, want the one failed not_released rule", rules)
	}
}

func TestRelease_BeforeAuthorize_TombstoneIsNotCountedAsStuck(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.clock.Set(time.Now())
	if _, err := e.release("L1", "000001"); err != nil {
		t.Fatal(err)
	}
	e.mustAuthorize(tap(s, "L1", "000001", 500))
	e.d.AgeReservation("L1", "000001", 10*time.Minute)

	if got := e.stuckReservations(5 * time.Minute); got != 0 {
		t.Fatalf("stuck reservations = %d, want 0: a tombstone is not an orphan", got)
	}
}

func TestRelease_BeforeAuthorize_Duplicate(t *testing.T) {
	e := newEnv(t)

	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.release("L1", "000001")
		return fmt.Sprint(resp.GetReleasedMinor()), err
	})

	if n := e.rows("reservations"); n != 1 {
		t.Fatalf("reservations = %d, want the one tombstone", n)
	}
}

func TestRelease_BeforeAuthorize_Concurrent(t *testing.T) {
	e := newEnv(t)

	idempotencytest.Concurrent(t, 20, func() (string, error) {
		resp, err := e.release("L1", "000001")
		return fmt.Sprint(resp.GetReleasedMinor()), err
	})

	if n := e.rows("reservations"); n != 1 {
		t.Fatalf("reservations = %d, want the one tombstone", n)
	}
}

// Release and Authorize of one (lifecycle, stan) race. Whichever takes the claim first, the end is one of two outcomes
// and both leave nothing reserved: an approval the Release then frees, or a tombstone the Authorize is declined on.
// Every repeat of the Authorize after the race gets its stored reply.
func TestRelease_AuthorizeRace_OneOutcome(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1_000_000})
	outcomes := map[string]int{}
	for round := range 50 {
		lifecycle := fmt.Sprintf("L%02d", round)
		var auth *policyv1.AuthorizeResponse
		var rel *policyv1.ReleaseResponse
		// Authorize reads the spender before it claims the key, so an even start always lets Release win; a staggered
		// start lets either take the claim first.
		lag := time.Duration(round%10) * time.Millisecond
		errs := together(
			func() (err error) { auth, err = e.authorize(tap(s, lifecycle, "000001", 500)); return err },
			func() (err error) { time.Sleep(lag); rel, err = e.release(lifecycle, "000001"); return err },
		)
		if err := firstError(errs); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}

		switch {
		case auth.Approved && rel.ReleasedMinor == 500:
			outcomes["approved then released"]++
		case !auth.Approved && auth.Reason == commonv1.Reason_REASON_LIFECYCLE_REVERSED && rel.ReleasedMinor == 0:
			outcomes["tombstone then declined"]++
		default:
			t.Fatalf("round %d: authorize %v, release %v; want one of the two outcomes", round, auth, rel)
		}
		if status, open := e.d.Reservation(lifecycle, "000001"); status != "released" || open != 0 {
			t.Fatalf("round %d: reservation %s with %d open, want released with 0", round, status, open)
		}

		idempotencytest.Concurrent(t, 5, func() (string, error) {
			resp, err := e.authorize(tap(s, lifecycle, "000001", 500))
			if err == nil && resp.DecisionId != auth.DecisionId {
				return "", fmt.Errorf("repeat decision %s, want the raced %s", resp.DecisionId, auth.DecisionId)
			}
			return resp.GetDecisionId() + fmt.Sprint(resp.GetApproved()), err
		})
	}
	if used := e.d.Used(s.ID); used != 0 || e.rows("reservations") != 50 || e.rows("decisions") != 50 {
		t.Fatalf("counter %d, reservations %d, decisions %d; want 0, 50, 50", used, e.rows("reservations"), e.rows("decisions"))
	}
	t.Logf("outcomes: %v", outcomes)
}

func TestRelease_CounterDrift_IsInternalNotSwallowed(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	e.mustAuthorize(tap(s, "L1", "000001", 500))
	if _, err := e.d.Owner.Exec(ctxT(t), `update limit_usage set used_minor = 100 where spender_id = $1`, s.ID); err != nil {
		t.Fatal(err)
	}

	_, err := e.release("L1", "000001")

	if status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal for a counter that disagrees with the reservation", err)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "reserved" || open != 500 {
		t.Fatalf("reservation %s with %d open; the failed release must roll back", status, open)
	}
}
