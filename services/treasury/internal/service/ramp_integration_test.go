//go:build integration

package service_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	enumspb "go.temporal.io/api/enums/v1"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

const (
	liqKey  = "liq:2026-12-04"
	rampKey = "ramp:liq:2026-12-04"
	buffer  = 5000
)

// rampSetup is setup with the ramp on and the treasury's StartCents final: ten blocks past the mint.
func rampSetup(t *testing.T) (*treasurytest.Env, *treasurytest.FakeStarter, *service.Service) {
	t.Helper()
	e := treasurytest.Start(t)
	e.Anvil.Mine(10)
	f := &treasurytest.FakeStarter{}
	s := service.New(e.DB.AppPool(4), e.Chain, f, service.Options{
		TaskQueue: transfer.TaskQueue, Treasury: e.Treasury, Token: e.Anvil.Token, Confirmations: 10, BufferMinor: buffer,
		Clock: e.Clock, Ramp: true,
	})
	return e, f, s
}

func ensureRamp(s *service.Service, net int64, rearm int32) (*treasuryv1.EnsureLiquidityResponse, error) {
	return s.EnsureLiquidity(context.Background(), &treasuryv1.EnsureLiquidityRequest{IntentKey: liqKey, NetMinor: net, Rearm: rearm})
}

func rampCall(s *service.Service, net int64, rearm int32) func() (string, error) {
	return func() (string, error) {
		resp, err := ensureRamp(s, net, rearm)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%v|%s|%s|%d", resp.GetReady(), resp.GetRampStatus(), resp.GetRampOrderKey(), resp.GetShortfallMinor()), nil
	}
}

func orders(t *testing.T, e *treasurytest.Env) []db.RampOrder {
	t.Helper()
	rows, err := e.DB.Owner.Query(context.Background(), `select * from ramp_orders order by intent_key`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.RampOrder])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func oneOrder(t *testing.T, e *treasurytest.Env) db.RampOrder {
	t.Helper()
	got := orders(t, e)
	if len(got) != 1 || got[0].IntentKey != rampKey {
		t.Fatalf("orders %+v, want exactly %s", got, rampKey)
	}
	return got[0]
}

func failOrder(t *testing.T, e *treasurytest.Env) {
	t.Helper()
	if _, err := e.DB.Owner.Exec(context.Background(), `update ramp_orders set status = 'failed', attempts = 3 where intent_key = $1`, rampKey); err != nil {
		t.Fatal(err)
	}
}

func requireRampStarts(t *testing.T, f *treasurytest.FakeStarter, runs int) {
	t.Helper()
	for _, o := range f.Starts() {
		if o.ID != rampKey || o.TaskQueue != transfer.TaskQueue || o.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY {
			t.Fatalf("start %+v, want %s on %s with ALLOW_DUPLICATE_FAILED_ONLY", o, rampKey, transfer.TaskQueue)
		}
	}
	if got := f.Runs(rampKey); got != runs {
		t.Fatalf("%d Ramp runs began, want %d", got, runs)
	}
}

func TestRamp_OneOrderPerShortfall_Duplicate(t *testing.T) {
	e, f, s := rampSetup(t)
	idempotencytest.Duplicate(t, rampCall(s, treasurytest.StartCents, 0))
	if got, _ := rampCall(s, treasurytest.StartCents, 0)(); got != "false|pending|"+rampKey+"|5000" {
		t.Fatalf("answer %s, want short by the buffer with a pending order", got)
	}
	oneOrder(t, e)
	requireRampStarts(t, f, 1)
}

func TestRamp_Concurrent_EnsureLiquidity_OneOrder(t *testing.T) {
	e, f, s := rampSetup(t)
	idempotencytest.Concurrent(t, 8, rampCall(s, treasurytest.StartCents, 0))
	if o := oneOrder(t, e); o.Status != ramp.Pending || o.AmountMinor != buffer {
		t.Fatalf("order %+v, want pending for %d", o, buffer)
	}
	requireRampStarts(t, f, 1)
}

func TestRamp_ShortfallIncludesBuffer(t *testing.T) {
	e, _, s := rampSetup(t)
	const net = treasurytest.StartCents + 12_345
	resp, err := ensureRamp(s, net, 0)
	if err != nil {
		t.Fatal(err)
	}
	if o := oneOrder(t, e); o.AmountMinor != net+buffer-treasurytest.StartCents || resp.GetShortfallMinor() != o.AmountMinor {
		t.Fatalf("order of %d, shortfall %d, want both net + buffer - cents = %d", o.AmountMinor, resp.GetShortfallMinor(), net+buffer-treasurytest.StartCents)
	}
	if o := oneOrder(t, e); o.BusinessDate.Format("2006-01-02") != "2026-12-04" {
		t.Fatalf("order date %s, want the liquidity key's", o.BusinessDate)
	}
}

func TestRamp_ExactlyEnough_NoOrder(t *testing.T) {
	e, f, s := rampSetup(t)
	resp, err := ensureRamp(s, treasurytest.StartCents-buffer, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetReady() || resp.GetRampStatus() != ramp.StatusNone || resp.GetRampOrderKey() != "" {
		t.Fatalf("answer %+v, want ready with no order", resp)
	}
	if n := len(orders(t, e)); n != 0 || len(f.Starts()) != 0 {
		t.Fatalf("%d orders and %d starts, want none", n, len(f.Starts()))
	}
}

func TestRamp_StoredAmountKept_OnLaterShortfall(t *testing.T) {
	e, _, s := rampSetup(t)
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	resp, err := ensureRamp(s, treasurytest.StartCents+1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if o := oneOrder(t, e); o.AmountMinor != buffer || resp.GetShortfallMinor() != buffer+1000 || resp.GetRampStatus() != ramp.StatusPending {
		t.Fatalf("order of %d, answer %+v: want the first amount %d kept while the answer reports today's shortfall", o.AmountMinor, resp, buffer)
	}
}

// A ready answer reports an existing order and never inserts, re-arms or starts anything.
func TestRamp_Ready_ReportsOrderOnly(t *testing.T) {
	e, f, s := rampSetup(t)
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	failOrder(t, e)
	resp, err := ensureRamp(s, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetReady() || resp.GetRampStatus() != ramp.StatusFailed || resp.GetRampOrderKey() != rampKey {
		t.Fatalf("answer %+v, want ready reporting the failed order", resp)
	}
	if o := oneOrder(t, e); o.Status != ramp.Failed || o.Rearms != 0 || len(f.Starts()) != 1 {
		t.Fatalf("order %+v after %d starts, want it left failed and no new start", o, len(f.Starts()))
	}
}

func TestRamp_FailedOrder_NotRestartedWithoutRearm(t *testing.T) {
	e, f, s := rampSetup(t)
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	failOrder(t, e)
	f.EndFailed(rampKey)
	resp, err := ensureRamp(s, treasurytest.StartCents, 0)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetReady() || resp.GetRampStatus() != ramp.StatusFailed || resp.GetRampOrderKey() != rampKey {
		t.Fatalf("answer %+v, want short with the failed order", resp)
	}
	if n := len(f.Starts()); n != 1 {
		t.Fatalf("%d starts, want only the first", n)
	}
}

// failedThenRearmed stores an order, fails its run, and returns the order as stored before the re-arm.
func failedThenRearmed(t *testing.T, e *treasurytest.Env, f *treasurytest.FakeStarter, s *service.Service) db.RampOrder {
	t.Helper()
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	failOrder(t, e)
	f.EndFailed(rampKey)
	return oneOrder(t, e)
}

func requireRearmedOnce(t *testing.T, e *treasurytest.Env, f *treasurytest.FakeStarter, s *service.Service, before db.RampOrder) {
	t.Helper()
	o := oneOrder(t, e)
	if o.Status != ramp.Pending || o.Rearms != 1 || o.Attempts != 0 || o.AmountMinor != before.AmountMinor {
		t.Fatalf("order %+v, want pending, rearms 1, attempts 0, amount %d", o, before.AmountMinor)
	}
	requireRampStarts(t, f, 2)

	failOrder(t, e)
	f.EndFailed(rampKey)
	if got, err := rampCall(s, treasurytest.StartCents, 1)(); err != nil || got != "false|failed|"+rampKey+"|5000" {
		t.Fatalf("rearm 1 again after a second failure = %s, %v, want the order left failed", got, err)
	}
	requireRampStarts(t, f, 2)
}

func TestRamp_Rearm_Duplicate(t *testing.T) {
	e, f, s := rampSetup(t)
	before := failedThenRearmed(t, e, f, s)
	idempotencytest.Duplicate(t, rampCall(s, treasurytest.StartCents, 1))
	requireRearmedOnce(t, e, f, s, before)
}

func TestRamp_Rearm_Concurrent(t *testing.T) {
	e, f, s := rampSetup(t)
	before := failedThenRearmed(t, e, f, s)
	idempotencytest.Concurrent(t, 8, rampCall(s, treasurytest.StartCents, 1))
	requireRearmedOnce(t, e, f, s, before)
}

func pendingRefs(t *testing.T, s *service.Service) map[string]int64 {
	t.Helper()
	resp, err := s.GetOnChainBalances(context.Background(), &treasuryv1.GetOnChainBalancesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, p := range resp.GetPending() {
		out[p.GetKind()+" "+p.GetRef()] = p.GetAmountBase()
	}
	return out
}

// rampToSent takes a stored order through the debit, ramp_out and the provider's send, and mines the send.
func rampToSent(t *testing.T, e *treasurytest.Env, acts *ramp.Activities) {
	t.Helper()
	for _, step := range []func(context.Context, string) error{acts.RampDebit, acts.RampPostOut, acts.RampSend} {
		if err := step(context.Background(), rampKey); err != nil {
			t.Fatal(err)
		}
	}
	e.Anvil.Mine(10)
}

func rampActs(t *testing.T, e *treasurytest.Env) *ramp.Activities {
	t.Helper()
	mock, _ := e.RampProvider(t, usdc.BaseFromCents(1_000_000))
	return &ramp.Activities{Pool: e.Pool, Ledger: e.Ledger, Bank: ramp.NewBankSim(treasurytest.NewFakeBank(t).URL), Provider: mock, Clock: e.Clock}
}

func finish(t *testing.T, acts *ramp.Activities) {
	t.Helper()
	hash, err := acts.RampAwait(context.Background(), rampKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := acts.RampFinish(context.Background(), rampKey, hash); err != nil {
		t.Fatal(err)
	}
}

// The provider's transfer is a pending inflow (INV-9) from the scan until the order is confirmed, then never again,
// whichever of the scanner and the workflow sees it first.
func TestRamp_PendingItemUntilConfirmed(t *testing.T) {
	e, _, s := rampSetup(t)
	acts := rampActs(t, e)
	scan := e.Scanner(&treasurytest.FakeStarter{})
	scan.RampProvider = e.Anvil.Accounts[5]
	if err := scan.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	rampToSent(t, e, acts)
	for range 2 {
		if err := scan.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	d := e.Deposits(t)
	if len(d) != 1 || d[0].Kind != "ramp" {
		t.Fatalf("deposits %+v, want the provider's transfer as one ramp row", d)
	}
	ref := fmt.Sprintf("deposit %s:%d", d[0].TxHash, d[0].LogIndex)
	if got := pendingRefs(t, s); got[ref] != usdc.BaseFromCents(buffer) || len(got) != 1 {
		t.Fatalf("pending %v, want only %s of %d before ramp_in", got, ref, usdc.BaseFromCents(buffer))
	}
	finish(t, acts)
	if got := pendingRefs(t, s); len(got) != 0 {
		t.Fatalf("pending %v after the order is confirmed, want none", got)
	}
}

func TestRamp_PendingItemUntilConfirmed_ScanAfterConfirm(t *testing.T) {
	e, _, s := rampSetup(t)
	acts := rampActs(t, e)
	scan := e.Scanner(&treasurytest.FakeStarter{})
	scan.RampProvider = e.Anvil.Accounts[5]
	if err := scan.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureRamp(s, treasurytest.StartCents, 0); err != nil {
		t.Fatal(err)
	}
	rampToSent(t, e, acts)
	finish(t, acts)
	for range 2 {
		if err := scan.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if d := e.Deposits(t); len(d) != 1 || d[0].Kind != "ramp" || d[0].Status != "confirmed" {
		t.Fatalf("deposits %+v, want the provider's transfer as one confirmed ramp row", d)
	}
	if got := pendingRefs(t, s); len(got) != 0 {
		t.Fatalf("pending %v with the order confirmed before the scan, want none", got)
	}
	if n := len(e.Ledger.Posts()); n != 2 {
		t.Fatalf("%d postings, want ramp_out and ramp_in only: the scanner posts nothing for a ramp", n)
	}
}
