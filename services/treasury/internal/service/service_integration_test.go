//go:build integration

package service_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }

const key = "settlement:2026-12-05"

// fakeStarter records every start. It fails the first failFirst starts, then answers err.
type fakeStarter struct {
	mu        sync.Mutex
	starts    []client.StartWorkflowOptions
	failFirst int
	err       error
}

func (f *fakeStarter) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, o)
	if f.failFirst > 0 {
		f.failFirst--
		return nil, errors.New("temporal unavailable")
	}
	return nil, f.err
}

func setup(t *testing.T) (*treasurytest.Env, *fakeStarter, *service.Service) {
	t.Helper()
	e := treasurytest.Start(t)
	f := &fakeStarter{}
	s := service.New(e.DB.AppPool(2), e.Chain, f, service.Options{
		TaskQueue: transfer.TaskQueue, Treasury: e.Treasury, Token: e.Anvil.Token, Confirmations: 10, BufferMinor: 5000, Clock: e.Clock,
	})
	return e, f, s
}

func recipient(t *testing.T) common.Address {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey)
}

func send(s *service.Service, to string, cents int64) (string, error) {
	resp, err := s.SendSettlement(context.Background(), &treasuryv1.SendSettlementRequest{IntentKey: key, ToAddress: to, AmountMinor: cents})
	if err != nil {
		return "", err
	}
	tr := resp.GetTransfer()
	return fmt.Sprintf("%s|%d|%s", tr.GetIntentKey(), tr.GetNonce(), tr.GetStatus()), nil
}

// requireOneTransfer checks INV-7 after repeated calls: one row, one nonce used, every start under the key with
// REJECT_DUPLICATE; then it drives the transfer and checks one on-chain transaction paid the recipient once.
func requireOneTransfer(t *testing.T, e *treasurytest.Env, f *fakeStarter, to common.Address, cents int64) {
	t.Helper()
	ctx := context.Background()
	var rows, next int64
	if err := e.DB.Owner.QueryRow(ctx, `select count(*) from transfers`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.Owner.QueryRow(ctx, `select next_nonce from nonces where address = $1`, e.Treasury.Hex()).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || next != 1 {
		t.Fatalf("%d transfers and next nonce %d, want 1 and 1 (seed 0 plus one intent)", rows, next)
	}
	f.mu.Lock()
	for _, o := range f.starts {
		if o.ID != key || o.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE || o.TaskQueue != transfer.TaskQueue {
			t.Fatalf("start %+v, want ID %s with REJECT_DUPLICATE on %s", o, key, transfer.TaskQueue)
		}
	}
	f.mu.Unlock()

	e.SignAndSubmit(t, key, 1)
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, key)
	if got := e.ChainNonce(t); got != 1 {
		t.Fatalf("treasury sent %d transactions, want 1", got)
	}
	if got := e.Anvil.BalanceOf(to); got != usdc.BaseFromCents(cents) {
		t.Fatalf("recipient holds %d base units, want exactly %d", got, usdc.BaseFromCents(cents))
	}
}

func TestSendSettlement_Duplicate(t *testing.T) {
	e, f, s := setup(t)
	to := recipient(t)
	idempotencytest.Duplicate(t, func() (string, error) { return send(s, to.Hex(), 1234) })
	first, err := send(s, to.Hex(), 1234)
	if err != nil {
		t.Fatal(err)
	}
	lower, err := send(s, strings.ToLower(to.Hex()), 1234)
	if err != nil || lower != first {
		t.Fatalf("repeat with a lowercase address = %q, %v, want %q", lower, err, first)
	}
	requireOneTransfer(t, e, f, to, 1234)
}

func TestSendSettlement_Concurrent(t *testing.T) {
	e, f, s := setup(t)
	to := recipient(t)
	idempotencytest.Concurrent(t, 8, func() (string, error) { return send(s, to.Hex(), 1234) })
	requireOneTransfer(t, e, f, to, 1234)
}

func TestSendSettlement_SameKeyOtherAmount_FailedPrecondition(t *testing.T) {
	_, _, s := setup(t)
	to := recipient(t).Hex()
	if _, err := send(s, to, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, to, 101); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("same key, other amount: %v, want FailedPrecondition", err)
	}
}

func TestSendSettlement_SameKeyOtherRecipient_FailedPrecondition(t *testing.T) {
	_, _, s := setup(t)
	if _, err := send(s, recipient(t).Hex(), 100); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, recipient(t).Hex(), 100); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("same key, other recipient: %v, want FailedPrecondition", err)
	}
}

func TestSendSettlement_WorkflowAlreadyCompleted_ReturnsRow(t *testing.T) {
	e, f, s := setup(t)
	f.err = serviceerror.NewWorkflowExecutionAlreadyStarted("workflow execution already completed", "", "run-1")
	got, err := send(s, recipient(t).Hex(), 100)
	if err != nil {
		t.Fatalf("a completed run: %v, want the stored row", err)
	}
	row := e.Transfer(t, key)
	if want := fmt.Sprintf("%s|%d|%s", key, row.Nonce, row.Status); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestSendSettlement_StartFailedEarlier_RepeatStarts(t *testing.T) {
	e, f, s := setup(t)
	f.failFirst = 1
	to := recipient(t).Hex()
	if _, err := send(s, to, 100); status.Code(err) != codes.Unavailable {
		t.Fatalf("failed start: %v, want Unavailable", err)
	}
	if row := e.Transfer(t, key); row.Status != "intent" {
		t.Fatalf("after the failed start the row is %s, want stored as intent", row.Status)
	}
	if _, err := send(s, to, 100); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	var rows int64
	if err := e.DB.Owner.QueryRow(context.Background(), `select count(*) from transfers`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if len(f.starts) != 2 || rows != 1 {
		t.Fatalf("%d starts and %d rows, want 2 starts (the repeat starts the workflow) and 1 row", len(f.starts), rows)
	}
}

func TestGetTransfer_UnknownKey_NotFound(t *testing.T) {
	_, _, s := setup(t)
	if _, err := s.GetTransfer(context.Background(), &treasuryv1.GetTransferRequest{IntentKey: key}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown key: %v, want NotFound", err)
	}
	to := recipient(t)
	if _, err := send(s, to.Hex(), 100); err != nil {
		t.Fatal(err)
	}
	resp, err := s.GetTransfer(context.Background(), &treasuryv1.GetTransferRequest{IntentKey: key})
	if err != nil || resp.GetTransfer().GetTo() != to.Hex() || resp.GetTransfer().GetAmountBase() != usdc.BaseFromCents(100) {
		t.Fatalf("stored key: %v, %v", resp, err)
	}
}
