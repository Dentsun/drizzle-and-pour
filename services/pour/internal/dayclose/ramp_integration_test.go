//go:build integration

package dayclose_test

import (
	"errors"
	"testing"

	"go.temporal.io/sdk/temporal"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
)

// While treasury's Ramp order is working, step 7 retries and blocks nothing: a clean ramp day leaves no exception.
func TestRamp_PendingOrder_RetriesWithoutBlocking(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.treasury.SetBalance(1000)
	e.treasury.SetRamp("pending", "ramp:liq:"+day)
	for range 3 {
		err := e.call("EnsureLiquidity", liquidity(), nil)
		var appErr *temporal.ApplicationError
		if err == nil || (errors.As(err, &appErr) && appErr.NonRetryable()) {
			t.Fatalf("EnsureLiquidity with a pending order: %v, want a retryable error", err)
		}
	}
	if b := e.row(t); b.status != "computed" || b.reason != "" {
		t.Fatalf("batch %+v, want it left computed with no block", b)
	}
	if blocked, ex := e.events(t, "settlement.blocked"), e.events(t, "settlement.exception"); blocked != 0 || ex != 0 {
		t.Fatalf("%d settlement.blocked and %d settlement.exception, want none", blocked, ex)
	}
}

func TestRamp_ProviderFailures_ThreeThenFailed_ExceptionOnce(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.treasury.SetBalance(1000)
	e.treasury.SetRamp("failed", "ramp:liq:"+day)
	in := liquidity()
	for i := range 3 {
		in.Rearm = int32(i) //nolint:gosec // G115: i < 3
		err := e.call("EnsureLiquidity", in, nil)
		var appErr *temporal.ApplicationError
		if !errors.As(err, &appErr) || appErr.Type() != dayclose.ErrTypeRampFailed || !appErr.NonRetryable() {
			t.Fatalf("EnsureLiquidity with a failed order: %v, want a non-retryable %s", err, dayclose.ErrTypeRampFailed)
		}
	}
	if b := e.row(t); b.status != "blocked" || b.reason != "liquidity_shortfall" {
		t.Fatalf("batch %+v, want blocked by liquidity_shortfall", b)
	}
	blocked := outboxPayloads[eventsv1.SettlementBlocked](t, e, "settlement.blocked")
	if len(blocked) != 1 || blocked[0].GetReason() != "liquidity_shortfall" {
		t.Fatalf("settlement.blocked %v, want one liquidity_shortfall", blocked)
	}
	ex := outboxPayloads[eventsv1.SettlementException](t, e, "settlement.exception")
	if len(ex) != 1 || ex[0].GetType() != "ramp_failed" || ex[0].GetExpectedMinor() != dayNet-1000 || ex[0].GetActualMinor() != 0 {
		t.Fatalf("settlement.exception %v, want one ramp_failed, expected %d (the shortfall), actual 0", ex, dayNet-1000)
	}
	if got := e.treasury.Rearms(); len(got) != 3 || got[0] != 0 || got[2] != 2 {
		t.Fatalf("treasury saw rearm %v, want each request's own value", got)
	}
}
