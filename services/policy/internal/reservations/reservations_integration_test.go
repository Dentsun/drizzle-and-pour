//go:build integration

package reservations_test

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/reservations"
)

func TestMain(m *testing.M) { os.Exit(policytest.Main(m)) }

const (
	reversed = eventsv1.HoldReleased_REASON_REVERSED
	expired  = eventsv1.HoldReleased_REASON_EXPIRED
	captured = eventsv1.HoldReleased_REASON_CAPTURED
)

func released(lifecycle string, minor, remaining int64, reason eventsv1.HoldReleased_Reason) *eventsv1.HoldReleased {
	return &eventsv1.HoldReleased{LifecycleId: lifecycle, ReleasedMinor: minor, RemainingHeldMinor: remaining, Reason: reason}
}

func voided(lifecycle, stan string, minor, remaining int64) *eventsv1.HoldReleased {
	ev := released(lifecycle, minor, remaining, reversed)
	ev.IncrementKey = "inc:" + lifecycle + ":" + stan
	return ev
}

// env is one policy database and a policy_app pool, the role the service runs as.
type env struct {
	t    *testing.T
	d    *policytest.DB
	pool *pgxpool.Pool
}

func newEnv(t *testing.T) *env {
	d := policytest.New(t)
	return &env{t: t, d: d, pool: d.AppPool(8)}
}

func (e *env) apply(ev *eventsv1.HoldReleased) error {
	return pgx.BeginFunc(context.Background(), e.pool, func(tx pgx.Tx) error {
		return reservations.ApplyHoldReleased(context.Background(), db.New(tx), ev)
	})
}

func (e *env) release(lifecycle, stan string) (int64, error) {
	var n int64
	err := pgx.BeginFunc(context.Background(), e.pool, func(tx pgx.Tx) (err error) {
		n, err = reservations.Release(context.Background(), db.New(tx), lifecycle, stan)
		return err
	})
	return n, err
}

func (e *env) mustApply(ev *eventsv1.HoldReleased) {
	e.t.Helper()
	if err := e.apply(ev); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mustRelease(lifecycle, stan string) int64 {
	e.t.Helper()
	n, err := e.release(lifecycle, stan)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) requireReservation(lifecycle, stan, wantStatus string, wantOpen int64) {
	e.t.Helper()
	if status, open := e.d.Reservation(lifecycle, stan); status != wantStatus || open != wantOpen {
		e.t.Fatalf("reservation %s/%s = %s with %d open, want %s with %d open", lifecycle, stan, status, open, wantStatus, wantOpen)
	}
}

func TestPolicy_HoldReleased_Reversed_ReleasesReservation(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("L", 2000, 0, reversed))

	e.requireReservation("L", "000001", "released", 0)
	if got := e.d.Used(sp); got != 0 {
		t.Fatalf("counter = %d, want 0", got)
	}
}

func TestPolicy_HoldReleased_Expired_ReleasesReservation(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("L", 2000, 0, expired))

	e.requireReservation("L", "000001", "released", 0)
	if got := e.d.Used(sp); got != 0 {
		t.Fatalf("counter = %d, want 0", got)
	}
}

func TestPolicy_HoldReleased_Captured_CommitsReservation(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("L", 2000, 0, captured))

	e.requireReservation("L", "000001", "committed", 0)
	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d, want 2000: a captured amount stays counted", got)
	}
	if n := e.mustRelease("L", "000001"); n != 0 {
		t.Fatalf("a direct release of a committed reservation gave back %d, want 0", n)
	}
	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d after the late release, want 2000", got)
	}
}

func TestPolicy_HoldReleased_Partial_LowersCounterByTheReleasedAmountOnly(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("L", 500, 1500, reversed))

	e.requireReservation("L", "000001", "reserved", 1500)
	if got := e.d.Used(sp); got != 1500 {
		t.Fatalf("counter = %d, want 1500", got)
	}
	e.mustApply(released("L", 1500, 0, reversed))
	e.requireReservation("L", "000001", "released", 0)
	if got := e.d.Used(sp); got != 0 {
		t.Fatalf("counter = %d, want 0", got)
	}
}

func TestPolicy_HoldReleased_PartialCapture_CommitsOnlyThatPart(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("L", 800, 1200, captured))

	e.requireReservation("L", "000001", "reserved", 1200)
	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d, want 2000", got)
	}
	e.mustApply(released("L", 1200, 0, reversed))
	e.requireReservation("L", "000001", "released", 0)
	if got := e.d.Used(sp); got != 800 {
		t.Fatalf("counter = %d, want the 800 that was committed", got)
	}
}

func TestPolicy_HoldReleased_UnknownLifecycleChangesNothing(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)

	e.mustApply(released("OTHER", 2000, 0, reversed))

	e.requireReservation("L", "000001", "reserved", 2000)
}

func TestPolicy_HoldReleased_UnspecifiedReasonIsRefused(t *testing.T) {
	e := newEnv(t)
	if err := e.apply(released("L", 1, 0, eventsv1.HoldReleased_REASON_UNSPECIFIED)); err == nil {
		t.Fatal("an event with no reason was applied")
	}
}

// A hold that is still being placed has its reservation, and a release only ever covers held money.
func TestPolicy_HoldReleased_PartialLeavesAnIncrementWhoseHoldIsNotPlacedYet(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000) // held
	e.d.Reserve(sp, "L", "000002", 300)  // reserved, the ledger has not incremented yet

	e.mustApply(released("L", 100, 1900, reversed))

	e.requireReservation("L", "000001", "reserved", 1900)
	e.requireReservation("L", "000002", "reserved", 300)
	if got := e.d.Used(sp); got != 2200 {
		t.Fatalf("counter = %d, want 2200", got)
	}
}

// A capture that leaves nothing held commits what the ledger held and gives back a reservation whose hold was never
// placed: that money was never authorized, so it must not stay counted against the day.
func TestPolicy_HoldReleased_FinalCapture_ReleasesAnIncrementThatWasNeverPlaced(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000) // held, then captured
	e.d.Reserve(sp, "L", "000002", 300)  // the ledger never incremented

	e.mustApply(released("L", 2000, 0, captured))

	e.requireReservation("L", "000001", "committed", 0)
	e.requireReservation("L", "000002", "released", 0)
	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d, want 2000: only the captured amount stays counted", got)
	}
}

// Place 2000 (stan 1), increment 300 (stan 2), increment 500 (stan 3), void the first increment: the ledger publishes
// hold.released with the increment's key and card-auth calls Release(L, 2). Whichever comes first, one effect.
func TestPolicy_IncrementVoid_EventAndDirectRelease_OneEffectInEitherOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		eventFirst bool
	}{
		{"event first", true},
		{"direct first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			sp := e.d.SeedSpender()
			e.d.Reserve(sp, "L", "000001", 2000)
			e.d.Reserve(sp, "L", "000002", 300)
			e.d.Reserve(sp, "L", "000003", 500)
			ev := voided("L", "000002", 300, 2500)

			if tc.eventFirst {
				e.mustApply(ev)
				e.mustRelease("L", "000002")
			} else {
				e.mustRelease("L", "000002")
				e.mustApply(ev)
			}

			e.requireReservation("L", "000001", "reserved", 2000)
			e.requireReservation("L", "000002", "released", 0)
			e.requireReservation("L", "000003", "reserved", 500)
			if got := e.d.Used(sp); got != 2500 {
				t.Fatalf("counter = %d, want 2500: the increment is given back once", got)
			}
		})
	}
}

// A void of the base authorization (a 91 on the first 0100) releases the whole hold at the ledger, increments included,
// and card-auth calls Release for the base reservation only.
func TestPolicy_FullVoid_EventAndDirectRelease_OneEffectInEitherOrder(t *testing.T) {
	for _, eventFirst := range []bool{true, false} {
		name := "direct first"
		if eventFirst {
			name = "event first"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			sp := e.d.SeedSpender()
			e.d.Reserve(sp, "L", "000001", 2000)
			e.d.Reserve(sp, "L", "000002", 300)
			ev := released("L", 2300, 0, reversed)

			if eventFirst {
				e.mustApply(ev)
				e.mustRelease("L", "000001")
			} else {
				e.mustRelease("L", "000001")
				e.mustApply(ev)
			}

			e.requireReservation("L", "000001", "released", 0)
			e.requireReservation("L", "000002", "released", 0)
			if got := e.d.Used(sp); got != 0 {
				t.Fatalf("counter = %d, want 0", got)
			}
		})
	}
}

func TestPolicy_IncrementVoid_KeyOfAnotherShapeFallsBackToTheOldestOpenReservation(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)
	e.d.Reserve(sp, "L", "000002", 300)
	ev := released("L", 300, 2000, reversed)
	ev.IncrementKey = "something-else"

	e.mustApply(ev)

	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d, want 2000", got)
	}
}

func TestRelease_Twice_NoOp(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)
	e.d.Reserve(sp, "M", "000001", 700)

	if first, second := e.mustRelease("L", "000001"), e.mustRelease("L", "000001"); first != 2000 || second != 0 {
		t.Fatalf("released %d then %d, want 2000 then 0", first, second)
	}
	if got := e.d.Used(sp); got != 700 {
		t.Fatalf("counter = %d, want 700", got)
	}
}

func TestRelease_UnknownReservation_NoOp(t *testing.T) {
	e := newEnv(t)
	if n := e.mustRelease("none", "000001"); n != 0 {
		t.Fatalf("released %d, want 0", n)
	}
}

func TestHoldReleased_ConcurrentWithDirectRelease_OneEffect(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)
	e.d.Reserve(sp, "L", "000002", 300)
	ev := voided("L", "000002", 300, 2000)

	var n atomic.Int32
	idempotencytest.Concurrent(t, 10, func() (string, error) {
		if n.Add(1)%2 == 0 {
			return "ok", e.apply(ev)
		}
		_, err := e.release("L", "000002")
		return "ok", err
	})

	e.requireReservation("L", "000002", "released", 0)
	if got := e.d.Used(sp); got != 2000 {
		t.Fatalf("counter = %d, want 2000: the increment is given back once", got)
	}
}

func TestPolicy_HoldReleased_CounterDrift_IsReportedAsSuch(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)
	if _, err := e.d.Owner.Exec(context.Background(), `delete from limit_usage where spender_id = $1`, sp); err != nil {
		t.Fatal(err)
	}

	if err := e.apply(released("L", 2000, 0, reversed)); !errors.Is(err, reservations.ErrCounterDrift) {
		t.Fatalf("err = %v, want ErrCounterDrift", err)
	}
}
