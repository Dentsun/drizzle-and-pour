//go:build integration

package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	enumspb "go.temporal.io/api/enums/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func sendKey(s *service.Service, k, to string, cents int64) error {
	_, err := s.SendSettlement(context.Background(), &treasuryv1.SendSettlementRequest{IntentKey: k, ToAddress: to, AmountMinor: cents})
	return err
}

func count(t *testing.T, e *treasurytest.Env, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.DB.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func setStatus(t *testing.T, e *treasurytest.Env, k, s string) {
	t.Helper()
	if _, err := e.DB.Owner.Exec(context.Background(), `update transfers set status = $1 where intent_key = $2`, s, k); err != nil {
		t.Fatal(err)
	}
}

// revert drives a stored settlement that pays more than treasury holds to its reverted end.
func revert(t *testing.T, e *treasurytest.Env, k string) {
	t.Helper()
	e.SignAndSubmit(t, k, 1)
	e.Anvil.Mine(10)
	if o, err := e.Acts.Await(context.Background(), k); err != nil || o.Verdict != transfer.Reverted {
		t.Fatalf("await %s = %+v, %v, want reverted", k, o, err)
	}
	if err := e.Acts.Fail(context.Background(), k); err != nil {
		t.Fatal(err)
	}
}

func TestSendSettlement_RetryKey_ValidatedAndStored(t *testing.T) {
	e, _, s := setup(t)
	to := recipient(t).Hex()
	if err := sendKey(s, key, to, treasurytest.StartCents+1); err != nil {
		t.Fatal(err)
	}
	revert(t, e, key)
	for _, bad := range []string{key + ":02", key + ":1", key + ":0", key + ":"} {
		if err := sendKey(s, bad, to, 100); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("SendSettlement(%s): %v, want InvalidArgument", bad, err)
		}
	}
	retry := key + ":2"
	if err := sendKey(s, retry, to, treasurytest.StartCents+1); err != nil {
		t.Fatalf("SendSettlement(%s) after %s failed: %v", retry, key, err)
	}
	if first, second := e.Transfer(t, key), e.Transfer(t, retry); second.Nonce != first.Nonce+1 || second.Kind != "settlement" {
		t.Fatalf("retry row %+v, want a settlement on the next nonce after %d", second, first.Nonce)
	}
	revert(t, e, retry)
	var date string
	for _, ev := range e.Events(t) {
		if f, ok := ev.Payload.(*eventsv1.TransferFailed); ok && f.GetIntentKey() == retry {
			date = f.GetBusinessDate()
		}
	}
	if date != "2026-12-05" {
		t.Fatalf("the retry's transfer.failed carries business date %q, want its settlement date 2026-12-05", date)
	}
}

func TestSendSettlement_RetryWhileEarlierIntentOpen_FailedPrecondition(t *testing.T) {
	e, _, s := setup(t)
	to := recipient(t).Hex()
	if err := sendKey(s, key, to, 100); err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, key, 1)
	for _, st := range []string{"submitted", "unverified", "cancelling"} {
		setStatus(t, e, key, st)
		if err := sendKey(s, key+":2", to, 100); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("a retry while %s is %s: %v, want FailedPrecondition", key, st, err)
		}
	}
	if n := count(t, e, `select count(*) from transfers`); n != 1 {
		t.Fatalf("%d transfers, want only the first intent", n)
	}
	if n := count(t, e, `select next_nonce from nonces`); n != 1 {
		t.Fatalf("next nonce %d, want 1: a refused retry takes no nonce", n)
	}
}

func TestInv7_OneConfirmedSettlementPerDay_AfterRetry(t *testing.T) {
	e, _, s := setup(t)
	to := recipient(t)
	cents := int64(treasurytest.StartCents + 1)
	if err := sendKey(s, key, to.Hex(), cents); err != nil {
		t.Fatal(err)
	}
	revert(t, e, key)
	e.Deposit(t, e.Treasury, usdc.BaseFromCents(1)) // now treasury holds the net, so the retry pays it

	retry := key + ":2"
	if err := sendKey(s, retry, to.Hex(), cents); err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, retry, 1)
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, retry)
	if err := sendKey(s, key+":3", to.Hex(), cents); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a third intent after a confirmed one: %v, want FailedPrecondition", err)
	}

	if n := count(t, e, `select count(*) from transfers where kind = 'settlement' and status = 'confirmed'
		and (intent_key = $1 or intent_key like $1 || ':%')`, key); n != 1 {
		t.Fatalf("%d confirmed settlements for the day, want 1", n)
	}
	if n := e.TokenTransfers(t, e.Treasury, to); n != 1 {
		t.Fatalf("%d token transfers from treasury to the recipient, want 1", n)
	}
	if got := e.Anvil.BalanceOf(to); got != usdc.BaseFromCents(cents) {
		t.Fatalf("the recipient holds %d base units, want exactly %d", got, usdc.BaseFromCents(cents))
	}
}

func cancelOnce(s *service.Service, k string) (string, error) {
	resp, err := s.CancelUnverified(context.Background(), &treasuryv1.CancelUnverifiedRequest{IntentKey: k})
	return resp.GetTransfer().GetStatus() + "|" + resp.GetCancelIntentKey(), err
}

// unverifiedDropped makes key unverified with its only attempt dropped from the node, so a cancel is what resolves it.
func unverifiedDropped(t *testing.T, e *treasurytest.Env) {
	t.Helper()
	_, at := e.Unverified(t, key, recipient(t), 300)
	e.Anvil.DropTx(common.HexToHash(at.TxHash))
}

// requireOneCancel checks a repeated CancelUnverified: one cancel row, every start the cancel's Resolve under
// REJECT_DUPLICATE, and no nonce taken.
func requireOneCancel(t *testing.T, e *treasurytest.Env, f *treasurytest.FakeStarter) {
	t.Helper()
	if n := count(t, e, `select count(*) from transfers where kind = 'cancel'`); n != 1 {
		t.Fatalf("%d cancel rows, want 1", n)
	}
	if n := count(t, e, `select next_nonce from nonces`); n != 1 {
		t.Fatalf("next nonce %d, want 1: the cancel reuses the transfer's nonce", n)
	}
	starts := f.Starts()
	if len(starts) == 0 {
		t.Fatal("no Resolve was started")
	}
	for _, o := range starts {
		if o.ID != "cancel:"+key || o.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE || o.TaskQueue != transfer.TaskQueue {
			t.Fatalf("start %+v, want ID cancel:%s with REJECT_DUPLICATE on %s", o, key, transfer.TaskQueue)
		}
	}
}

func TestCancelUnverified_Duplicate(t *testing.T) {
	e, f, s := setup(t)
	unverifiedDropped(t, e)
	idempotencytest.Duplicate(t, func() (string, error) { return cancelOnce(s, key) })
	if got, _ := cancelOnce(s, key); got != "cancelling|cancel:"+key {
		t.Fatalf("CancelUnverified = %s, want cancelling|cancel:%s", got, key)
	}
	requireOneCancel(t, e, f)
}

func TestCancelUnverified_Concurrent(t *testing.T) {
	e, f, s := setup(t)
	unverifiedDropped(t, e)
	idempotencytest.Concurrent(t, 5, func() (string, error) { return cancelOnce(s, key) })
	if got, _ := cancelOnce(s, key); got != "cancelling|cancel:"+key {
		t.Fatalf("CancelUnverified = %s, want cancelling|cancel:%s", got, key)
	}
	requireOneCancel(t, e, f)
}

func TestCancelUnverified_NotUnverified_FailedPrecondition(t *testing.T) {
	e, _, s := setup(t)
	if _, err := cancelOnce(s, key); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown key: %v, want NotFound", err)
	}
	if err := sendKey(s, key, recipient(t).Hex(), 100); err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, key, 1)
	_, err := cancelOnce(s, key)
	if status.Code(err) != codes.FailedPrecondition || !strings.HasPrefix(status.Convert(err).Message(), "not_unverified") {
		t.Fatalf("a submitted transfer: %v, want FailedPrecondition not_unverified", err)
	}
}

func TestCancelUnverified_NotSettlementKey_InvalidArgument(t *testing.T) {
	_, _, s := setup(t)
	for _, k := range []string{"sweep:0xabc:0", "cancel:" + key, key + ":01", ""} {
		if _, err := cancelOnce(s, k); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("CancelUnverified(%q): %v, want InvalidArgument", k, err)
		}
	}
}
