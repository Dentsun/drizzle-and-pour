//go:build integration

package transfer_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }

func recipient(t *testing.T) common.Address {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey)
}

func requirePending(t *testing.T, e *treasurytest.Env, key string) {
	t.Helper()
	_, err := e.Acts.Await(context.Background(), key)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypePending {
		t.Fatalf("await %s: %v, want a retryable %s error", key, err, transfer.ErrTypePending)
	}
}

func requireEvents(t *testing.T, e *treasurytest.Env, want ...treasurytest.Event) {
	t.Helper()
	got := e.Events(t)
	if len(got) != len(want) {
		t.Fatalf("outbox has %d events %v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i].AggregateID != want[i].AggregateID || got[i].Type != want[i].Type || !proto.Equal(got[i].Payload, want[i].Payload) {
			t.Fatalf("event %d = %s %s %v, want %s %s %v", i, got[i].AggregateID, got[i].Type, got[i].Payload,
				want[i].AggregateID, want[i].Type, want[i].Payload)
		}
	}
}

// sendRaw submits a stored raw transaction the way a crashed treasury would have, and returns the node's answer.
func sendRaw(t *testing.T, e *treasurytest.Env, raw []byte) error {
	t.Helper()
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	return e.Anvil.Client.SendTransaction(context.Background(), tx)
}

func TestTransfer_ConfirmsAtTenBlocks(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	planned := e.Settle(t, key, to, 1234)
	e.SignAndSubmit(t, key, 1)

	e.Anvil.Mine(9)
	requirePending(t, e, key)
	if row := e.Transfer(t, key); row.Status != "submitted" || row.Confirmations != 9 {
		t.Fatalf("after 9 blocks: status %s, confirmations %d, want submitted, 9", row.Status, row.Confirmations)
	}
	requireEvents(t, e)

	e.Anvil.Mine(1)
	o := e.AwaitConfirm(t, key)
	row := e.Transfer(t, key)
	if row.Status != "confirmed" || row.Confirmations != 10 || row.TxHash != o.TxHash || *row.BlockNumber != int64(o.BlockNumber) { //nolint:gosec // G115: a test chain's height
		t.Fatalf("after 10 blocks: %+v, want confirmed with 10 confirmations at %+v", row, o)
	}
	requireEvents(t, e, treasurytest.Event{AggregateID: key, Type: "transfer.confirmed", Payload: &eventsv1.TransferConfirmed{
		IntentKey: key, Kind: "settlement", From: e.Treasury.Hex(), To: to.Hex(), AmountBase: 12_340_000,
		Nonce: uint64(planned.Nonce), TxHash: o.TxHash, BlockNumber: o.BlockNumber, //nolint:gosec // G115: nonces are non-negative
	}})
	if err := e.Acts.Confirm(context.Background(), key, o); err != nil {
		t.Fatal(err)
	}
	if got := len(e.Events(t)); got != 1 {
		t.Fatalf("a retried Confirm left %d events, want 1", got)
	}
	if got := e.Anvil.BalanceOf(to); got != 12_340_000 {
		t.Fatalf("recipient holds %d base units, want 12340000", got)
	}
}

func TestNonces_ConcurrentPlans_NoGapNoReuse(t *testing.T) {
	e := treasurytest.Start(t)
	const n = 8
	nonces := make([]int64, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nonces[i] = e.Settle(t, fmt.Sprintf("settlement:2026-11-%02d", i+1), recipient(t), 100).Nonce
		}()
	}
	wg.Wait()
	slices.Sort(nonces)
	for i, got := range nonces {
		if got != int64(i) {
			t.Fatalf("nonces %v, want 0..%d with no gap and no reuse", nonces, n-1)
		}
	}
}

func TestTransfer_Stuck_ResignsSameNonceHigherFee_OneMined(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	e.Settle(t, key, to, 500)
	first := e.SignAndSubmit(t, key, 1)
	requirePending(t, e, key)

	e.Clock.Advance(e.Acts.StuckAfter)
	o, err := e.Acts.Await(context.Background(), key)
	if err != nil || o.Verdict != transfer.Stuck {
		t.Fatalf("await after StuckAfter = %+v, %v, want stuck", o, err)
	}
	second := e.SignAndSubmit(t, key, 2)
	attempts := e.Attempts(t, key)
	if len(attempts) != 2 || attempts[1].MaxFeePerGas <= attempts[0].MaxFeePerGas ||
		attempts[1].MaxPriorityFeePerGas <= attempts[0].MaxPriorityFeePerGas {
		t.Fatalf("attempts %+v, want a second one with higher fees", attempts)
	}

	e.Anvil.Mine(1)
	var minedHashes []string
	for _, h := range []string{first.TxHash, second.TxHash} {
		if _, err := e.Anvil.Client.TransactionReceipt(context.Background(), common.HexToHash(h)); err == nil {
			minedHashes = append(minedHashes, h)
		}
	}
	if len(minedHashes) != 1 {
		t.Fatalf("%d of the two attempts were mined, want exactly 1", len(minedHashes))
	}
	e.Anvil.Mine(9)
	if o := e.AwaitConfirm(t, key); o.TxHash != minedHashes[0] {
		t.Fatalf("confirmed %s, want the mined %s", o.TxHash, minedHashes[0])
	}
	if got := e.Anvil.BalanceOf(to); got != usdc.BaseFromCents(500) {
		t.Fatalf("recipient holds %d base units, want one payment of %d", got, usdc.BaseFromCents(500))
	}
	if got := e.ChainNonce(t); got != 1 {
		t.Fatalf("treasury nonce %d, want 1", got)
	}
}

func TestTransfer_ReorgBeforeTenConfirmations_ResubmitsStoredRawTx(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	e.Settle(t, key, to, 700)
	e.SignAndSubmit(t, key, 1)
	e.Anvil.Mine(4)
	requirePending(t, e, key)
	if c := e.Transfer(t, key).Confirmations; c != 4 {
		t.Fatalf("confirmations %d before the reorg, want 4", c)
	}

	e.Anvil.Reorg(4)
	requirePending(t, e, key) // no receipt any more: the stored bytes are sent again
	if row := e.Transfer(t, key); row.Confirmations != 0 || row.BlockNumber != nil {
		t.Fatalf("after the reorg: confirmations %d, block %v, want 0 and none", row.Confirmations, row.BlockNumber)
	}
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, key)

	if got := e.Signer.Signings(); got != 1 {
		t.Fatalf("the signer signed %d times, want 1: a reorg resubmits, never re-signs", got)
	}
	if got := len(e.Attempts(t, key)); got != 1 {
		t.Fatalf("%d attempts, want 1", got)
	}
	if got := e.Anvil.BalanceOf(to); got != usdc.BaseFromCents(700) {
		t.Fatalf("recipient holds %d base units, want %d", got, usdc.BaseFromCents(700))
	}
}

func TestTransfer_AlreadyKnown_CountsAsSubmitted(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	e.SignAndSubmit(t, key, 1)
	t.Logf("anvil's answer to a duplicate send: %v", sendRaw(t, e, e.Attempts(t, key)[0].RawTx))
	if err := e.Acts.Submit(context.Background(), key, 1); err != nil {
		t.Fatalf("a second Submit of the same bytes: %v, want it counted as submitted", err)
	}
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, key)
	if got := e.ChainNonce(t); got != 1 {
		t.Fatalf("treasury nonce %d, want 1", got)
	}
}

func TestTransfer_CrashBetweenSignAndSubmit_NoSecondSignature(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	first, err := e.Acts.Sign(context.Background(), key, 1)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.Acts.Sign(context.Background(), key, 1) // the activity's retry after a crash
	if err != nil {
		t.Fatal(err)
	}
	if again != first || e.Signer.Signings() != 1 {
		t.Fatalf("retried Sign returned %+v after %+v with %d signings, want the stored attempt and 1 signing", again, first, e.Signer.Signings())
	}
	attempts := e.Attempts(t, key)
	if len(attempts) != 1 {
		t.Fatalf("%d attempts, want 1", len(attempts))
	}
	if err := e.Acts.Submit(context.Background(), key, 1); err != nil {
		t.Fatal(err)
	}
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, key)
	tx, _, err := e.Anvil.Client.TransactionByHash(context.Background(), common.HexToHash(first.TxHash))
	if err != nil {
		t.Fatal(err)
	}
	sent, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, attempts[0].RawTx) {
		t.Fatal("the mined transaction's bytes differ from the stored raw_tx")
	}
}

// risingFees is a chain whose suggested fees go up on every call, as a busy chain's do between two retries.
type risingFees struct {
	chain.Adapter
	calls int64
}

func (r *risingFees) SuggestFees(ctx context.Context) (int64, int64, error) {
	maxFee, tip, err := r.Adapter.SuggestFees(ctx)
	r.calls++
	return maxFee + r.calls, tip + r.calls, err
}

// lostReply is a signer whose first signature is made and stored but never reaches the caller.
type lostReply struct {
	*treasurytest.FakeSigner
	lost bool
}

func (l *lostReply) SignTransaction(ctx context.Context, in *signerv1.SignTransactionRequest, opts ...grpc.CallOption) (*signerv1.SignTransactionResponse, error) {
	resp, err := l.FakeSigner.SignTransaction(ctx, in, opts...)
	if err == nil && !l.lost {
		l.lost = true
		return nil, status.Error(codes.Unavailable, "connection reset")
	}
	return resp, err
}

func TestTransfer_SignRetryAfterLostReply_SameRequestNoRefusal(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	acts := *e.Acts
	acts.Chain = &risingFees{Adapter: e.Chain}
	acts.Signer = &lostReply{FakeSigner: e.Signer}

	if _, err := acts.Sign(context.Background(), key, 1); status.Code(err) != codes.Unavailable {
		t.Fatalf("first Sign: %v, want the lost reply's Unavailable", err)
	}
	at, err := acts.Sign(context.Background(), key, 1) // the activity's retry, on a chain whose fees have moved
	if err != nil {
		t.Fatalf("retried Sign: %v, want the signature the signer already made", err)
	}
	if got := e.Signer.Signings(); got != 1 {
		t.Fatalf("the signer signed %d times, want 1", got)
	}
	attempts := e.Attempts(t, key)
	if len(attempts) != 1 || attempts[0].TxHash == nil || *attempts[0].TxHash != at.TxHash {
		t.Fatalf("attempts %+v, want one holding %s", attempts, at.TxHash)
	}
}

func requireMismatch(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeMismatch || !appErr.NonRetryable() {
		t.Fatalf("Sign: %v, want a non-retryable %s error", err, transfer.ErrTypeMismatch)
	}
}

func TestTransfer_SignKeyReused_MismatchThenCancelBurnsNonce(t *testing.T) {
	e := treasurytest.Start(t)
	planned := e.Settle(t, key, recipient(t), 300)
	if _, err := e.Signer.SignTransaction(context.Background(), &signerv1.SignTransactionRequest{
		IdempotencyKey: key + ":1", KeyLabel: transfer.KeyLabel, ChainId: 1, To: e.Treasury.Hex(), GasLimit: 21_000,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := e.Acts.Sign(context.Background(), key, 1)
	requireMismatch(t, err)

	// The workflow refuses a mismatched first attempt, so its nonce is used by the cancel and no gap is left.
	cancelKey, err := e.Acts.Refuse(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, cancelKey, 1)
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, cancelKey)
	if c := e.Transfer(t, cancelKey); c.Nonce != planned.Nonce || c.FromAddress != planned.FromAddress {
		t.Fatalf("cancel row %+v, want nonce %d from %s", c, planned.Nonce, planned.FromAddress)
	}
	if got := e.ChainNonce(t); got != uint64(planned.Nonce)+1 { //nolint:gosec // G115: nonces are non-negative
		t.Fatalf("treasury nonce %d, want %d", got, planned.Nonce+1)
	}
}

// otherFees signs with a higher fee cap than asked for.
type otherFees struct{ *treasurytest.FakeSigner }

func (o otherFees) SignTransaction(ctx context.Context, in *signerv1.SignTransactionRequest, opts ...grpc.CallOption) (*signerv1.SignTransactionResponse, error) {
	in = proto.Clone(in).(*signerv1.SignTransactionRequest)
	in.MaxFeePerGas++
	return o.FakeSigner.SignTransaction(ctx, in, opts...)
}

func TestTransfer_SignerReturnsOtherFees_Mismatch(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	acts := *e.Acts
	acts.Signer = otherFees{e.Signer}
	_, err := acts.Sign(context.Background(), key, 1)
	requireMismatch(t, err)
	if at := e.Attempts(t, key); len(at) != 0 {
		t.Fatalf("signed attempts %+v, want none stored", at)
	}
}

func TestNonces_SeededSender_RepeatPlanNeedsNoChain(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	first := e.Settle(t, key, to, 300)
	in, err := transfer.Settlement(key, e.Treasury, e.Anvil.Token, to, usdc.BaseFromCents(300), e.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	again, err := transfer.Plan(context.Background(), e.Pool, chainDown{e.Chain}, in)
	if err != nil || again.Nonce != first.Nonce {
		t.Fatalf("repeat plan with the chain down = nonce %d, %v, want the stored nonce %d", again.Nonce, err, first.Nonce)
	}
}

type chainDown struct{ chain.Adapter }

func (chainDown) PendingNonce(context.Context, common.Address) (uint64, error) {
	return 0, errors.New("chain down")
}

func TestTransfer_CrashAfterSubmitBeforeRecord_OneTransfer(t *testing.T) {
	for _, minedBefore := range []bool{false, true} {
		t.Run(map[bool]string{false: "still pending", true: "already mined"}[minedBefore], func(t *testing.T) {
			e := treasurytest.Start(t)
			to := recipient(t)
			e.Settle(t, key, to, 900)
			if _, err := e.Acts.Sign(context.Background(), key, 1); err != nil {
				t.Fatal(err)
			}
			raw := e.Attempts(t, key)[0].RawTx
			if err := sendRaw(t, e, raw); err != nil { // sent, then the process died before recording it
				t.Fatal(err)
			}
			if minedBefore {
				e.Anvil.Mine(1)
			}
			t.Logf("anvil's answer to the same bytes again: %v", sendRaw(t, e, raw))

			if err := e.Acts.Submit(context.Background(), key, 1); err != nil {
				t.Fatalf("Submit after the crash: %v, want it counted as submitted", err)
			}
			e.Anvil.Mine(10)
			e.AwaitConfirm(t, key)
			if got := e.ChainNonce(t); got != 1 {
				t.Fatalf("treasury nonce %d, want 1", got)
			}
			if got := e.Anvil.BalanceOf(to); got != usdc.BaseFromCents(900) {
				t.Fatalf("recipient holds %d base units, want one payment of %d", got, usdc.BaseFromCents(900))
			}
		})
	}
}

// The chaos test's crash hook runs after the node has the transaction and before treasury records it as sent, and only
// for a settlement: a sweep or a cancel goes through Submit without it.
func TestSubmit_CrashHook_FiresAfterSendBeforeRecord(t *testing.T) {
	e := treasurytest.Start(t)
	var fired []string
	e.Acts.AfterSend = func(intentKey string) {
		fired = append(fired, intentKey)
		at := e.Attempts(t, intentKey)[0]
		if at.SubmittedAt != nil {
			t.Errorf("%s: the hook ran after submitted_at was recorded", intentKey)
		}
		if _, pending, err := e.Anvil.Client.TransactionByHash(context.Background(), common.HexToHash(*at.TxHash)); err != nil || !pending {
			t.Errorf("%s: the node has no pending transaction %s (pending %v, err %v)", intentKey, *at.TxHash, pending, err)
		}
	}
	const sweepKey = "sweep:0x0000000000000000000000000000000000000000000000000000000000000001:0"
	e.Settle(t, key, recipient(t), 100)
	e.Settle(t, sweepKey, recipient(t), 100)
	e.SignAndSubmit(t, key, 1)
	e.SignAndSubmit(t, sweepKey, 1)

	if !slices.Equal(fired, []string{key}) {
		t.Fatalf("the hook fired for %v, want only %s", fired, key)
	}
	if e.Attempts(t, key)[0].SubmittedAt == nil {
		t.Error("Submit returned without recording submitted_at")
	}
}

func TestTransfer_Reverted_FailedAndEvent(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), treasurytest.StartCents+1)
	e.SignAndSubmit(t, key, 1)
	e.Anvil.Mine(10)
	o, err := e.Acts.Await(context.Background(), key)
	if err != nil || o.Verdict != transfer.Reverted {
		t.Fatalf("await = %+v, %v, want reverted", o, err)
	}
	for range 2 { // the second is a retry after the commit
		if err := e.Acts.Fail(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.Transfer(t, key).Status; s != "failed" {
		t.Fatalf("status %s, want failed", s)
	}
	requireEvents(t, e, treasurytest.Event{AggregateID: key, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
		IntentKey: key, Reason: "reverted", Kind: "settlement", BusinessDate: "2026-12-05",
	}})
}

func TestTransfer_SignerRefused_CancelsNonce_NextTransferConfirms(t *testing.T) {
	e := treasurytest.Start(t)
	refusedTo, okTo := recipient(t), recipient(t)
	const keyA, keyB = "settlement:2026-12-04", "settlement:2026-12-05"
	a := e.Settle(t, keyA, refusedTo, 100)
	b := e.Settle(t, keyB, okTo, 200)
	if b.Nonce != a.Nonce+1 {
		t.Fatalf("nonces %d and %d, want consecutive", a.Nonce, b.Nonce)
	}
	e.Signer.Refuse(refusedTo, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)

	_, err := e.Acts.Sign(context.Background(), keyA, 1)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeRefused || !appErr.NonRetryable() {
		t.Fatalf("sign A: %v, want a non-retryable %s error", err, transfer.ErrTypeRefused)
	}
	cancelA := "cancel:" + keyA
	for range 2 { // the second is a retry after the commit
		got, err := e.Acts.Refuse(context.Background(), keyA)
		if err != nil || got != cancelA {
			t.Fatalf("refuse A = %q, %v, want %q", got, err, cancelA)
		}
	}
	e.SignAndSubmit(t, cancelA, 1)
	e.SignAndSubmit(t, keyB, 1)
	e.Anvil.Mine(10)
	oc := e.AwaitConfirm(t, cancelA)
	ob := e.AwaitConfirm(t, keyB)

	if s := e.Transfer(t, keyA).Status; s != "cancelled" {
		t.Fatalf("A is %s, want cancelled", s)
	}
	c := e.Transfer(t, cancelA)
	if c.Status != "confirmed" || c.Kind != "cancel" || c.Nonce != a.Nonce || c.AmountBase != 0 ||
		c.FromAddress != e.Treasury.Hex() || c.ToAddress != e.Treasury.Hex() {
		t.Fatalf("cancel row %+v, want a confirmed zero-value self-transfer on nonce %d", c, a.Nonce)
	}
	if s := e.Transfer(t, keyB).Status; s != "confirmed" {
		t.Fatalf("B is %s, want confirmed", s)
	}
	if got := e.ChainNonce(t); got != uint64(a.Nonce)+2 { //nolint:gosec // G115: nonces are non-negative
		t.Fatalf("treasury nonce %d, want %d", got, a.Nonce+2)
	}
	if got := e.Anvil.BalanceOf(refusedTo); got != 0 {
		t.Fatalf("the refused recipient holds %d base units, want 0", got)
	}
	treasury := e.Treasury.Hex()
	requireEvents(t, e,
		treasurytest.Event{AggregateID: keyA, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
			IntentKey: keyA, Reason: "refused", CancelIntentKey: cancelA, Kind: "settlement", BusinessDate: "2026-12-04",
		}},
		treasurytest.Event{AggregateID: cancelA, Type: "transfer.confirmed", Payload: &eventsv1.TransferConfirmed{
			IntentKey: cancelA, Kind: "cancel", From: treasury, To: treasury, Nonce: uint64(a.Nonce), TxHash: oc.TxHash, BlockNumber: oc.BlockNumber, //nolint:gosec // G115: nonces are non-negative
		}},
		treasurytest.Event{AggregateID: keyB, Type: "transfer.confirmed", Payload: &eventsv1.TransferConfirmed{
			IntentKey: keyB, Kind: "settlement", From: treasury, To: okTo.Hex(), AmountBase: usdc.BaseFromCents(200),
			Nonce: uint64(b.Nonce), TxHash: ob.TxHash, BlockNumber: ob.BlockNumber, //nolint:gosec // G115: as above
		}},
	)
}

// runTransfer runs the whole Transfer workflow on e's real activities, mining ten blocks whenever Await starts, and
// returns the workflow's error.
func runTransfer(t *testing.T, e *treasurytest.Env, key string) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(e.Acts)
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		if info.ActivityType.Name == "Await" {
			e.Anvil.Mine(10)
		}
	})
	env.ExecuteWorkflow(transfer.Transfer, key)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	return env.GetWorkflowError()
}

func TestTransfer_BadReceipt_NeverLeftSubmitted(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 400)
	// The signed call data still moves the planned amount, so the mined Transfer log no longer matches the row.
	if _, err := e.DB.Owner.Exec(context.Background(), `update transfers set amount_base = amount_base + 1 where intent_key = $1`, key); err != nil {
		t.Fatal(err)
	}

	err := runTransfer(t, e, key)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeUnverified {
		t.Fatalf("workflow error = %v, want an application error of type %s", err, transfer.ErrTypeUnverified)
	}
	if s := e.Transfer(t, key).Status; s != "unverified" {
		t.Fatalf("status %s after %v, want unverified, never left submitted", s, err)
	}
	requireEvents(t, e, treasurytest.Event{AggregateID: key, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
		IntentKey: key, Reason: "unverified", Kind: "settlement", BusinessDate: "2026-12-05",
	}})
}

func requireUnverifiedOutcome(t *testing.T, o transfer.Outcome, err error) {
	t.Helper()
	if err != nil || o.Verdict != transfer.Unverified {
		t.Fatalf("await = %+v, %v, want unverified and no error", o, err)
	}
}

// markUnverified runs MarkUnverified twice, the second as a retry after the commit.
func markUnverified(t *testing.T, e *treasurytest.Env, key string) {
	t.Helper()
	for range 2 {
		if err := e.Acts.MarkUnverified(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
}

func unverifiedEvent(key, kind, date string) treasurytest.Event {
	return treasurytest.Event{AggregateID: key, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
		IntentKey: key, Reason: "unverified", Kind: kind, BusinessDate: date,
	}}
}

func TestTransfer_ForeignReceipt_Unverified(t *testing.T) {
	e := treasurytest.Start(t)
	planned := e.Settle(t, key, recipient(t), 300)
	// Another transaction from the treasury key takes the nonce first, so the transfer can never have a receipt.
	other := "cancel:" + key
	if err := db.New(e.DB.Owner).InsertCancel(context.Background(), db.InsertCancelParams{
		IntentKey: other, Address: planned.FromAddress, Nonce: planned.Nonce, GasLimit: 21_000, Now: e.Clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	e.SignAndSubmit(t, other, 1)
	e.Anvil.Mine(10)

	e.SignAndSubmit(t, key, 1)
	e.Anvil.Mine(1)
	o, err := e.Acts.Await(context.Background(), key)
	requireUnverifiedOutcome(t, o, err)
}

func TestTransfer_WaitTimeout_Unverified(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	e.SignAndSubmit(t, key, 1)
	e.Clock.Advance(e.Acts.ConfirmTimeout)

	o, err := e.Acts.Await(context.Background(), key)
	requireUnverifiedOutcome(t, o, err)
	markUnverified(t, e, key)
	if s := e.Transfer(t, key).Status; s != "unverified" {
		t.Fatalf("status %s, want unverified", s)
	}
	requireEvents(t, e, unverifiedEvent(key, "settlement", "2026-12-05"))
}

func TestTransfer_ResignCap_Unverified(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	n := e.Acts.MaxAttempts
	for i := 1; i <= n; i++ {
		e.SignAndSubmit(t, key, i)
		e.Clock.Advance(e.Acts.StuckAfter)
		o, err := e.Acts.Await(context.Background(), key)
		if i < n {
			if err != nil || o.Verdict != transfer.Stuck {
				t.Fatalf("attempt %d: await = %+v, %v, want stuck", i, o, err)
			}
			continue
		}
		requireUnverifiedOutcome(t, o, err)
	}
	if got := e.Signer.Signings(); got != n {
		t.Fatalf("the signer signed %d times, want %d", got, n)
	}
	if got := len(e.Attempts(t, key)); got != n {
		t.Fatalf("%d attempts, want %d: none past the cap", got, n)
	}
}

func cancelRows(t *testing.T, e *treasurytest.Env, key string) int {
	t.Helper()
	var n int
	if err := e.DB.Owner.QueryRow(context.Background(), `select count(*) from transfers where intent_key = $1`, "cancel:"+key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func requireRefused(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeRefused {
		t.Fatalf("sign: %v, want %s", err, transfer.ErrTypeRefused)
	}
}

func TestTransfer_RefusalOnRetry_Unverified(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	e.Settle(t, key, to, 300)
	e.SignAndSubmit(t, key, 1)
	e.Clock.Advance(e.Acts.StuckAfter)
	if o, err := e.Acts.Await(context.Background(), key); err != nil || o.Verdict != transfer.Stuck {
		t.Fatalf("await = %+v, %v, want stuck", o, err)
	}
	e.Signer.Refuse(to, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)
	_, err := e.Acts.Sign(context.Background(), key, 2)
	requireRefused(t, err)

	markUnverified(t, e, key)
	if s := e.Transfer(t, key).Status; s != "unverified" {
		t.Fatalf("status %s, want unverified", s)
	}
	requireEvents(t, e, unverifiedEvent(key, "settlement", "2026-12-05"))
	if n := cancelRows(t, e, key); n != 0 {
		t.Fatalf("%d cancel rows, want none: attempt 1 may still be mined on the nonce", n)
	}
}

func TestTransfer_RefusalOnCancel_Unverified(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	e.Settle(t, key, to, 300)
	e.Signer.Refuse(to, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)
	_, err := e.Acts.Sign(context.Background(), key, 1)
	requireRefused(t, err)
	cancelKey, err := e.Acts.Refuse(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	e.Signer.Refuse(e.Treasury, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)
	_, err = e.Acts.Sign(context.Background(), cancelKey, 1)
	requireRefused(t, err)

	markUnverified(t, e, cancelKey)
	if c := e.Transfer(t, cancelKey); c.Status != "unverified" || c.Kind != "cancel" {
		t.Fatalf("cancel row is %s %s, want an unverified cancel", c.Status, c.Kind)
	}
	if s := e.Transfer(t, key).Status; s != "cancelled" {
		t.Fatalf("the refused intent is %s, want it still cancelled", s)
	}
	requireEvents(t, e,
		treasurytest.Event{AggregateID: key, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
			IntentKey: key, Reason: "refused", CancelIntentKey: cancelKey, Kind: "settlement", BusinessDate: "2026-12-05",
		}},
		unverifiedEvent(cancelKey, "cancel", "2026-12-06"), // a cancel key carries no date: the clock's UTC day
	)
}

func TestTransfer_Unverified_EventAndStatusInOneTransaction(t *testing.T) {
	e := treasurytest.Start(t)
	e.Settle(t, key, recipient(t), 300)
	e.SignAndSubmit(t, key, 1)
	if _, err := e.DB.Owner.Exec(context.Background(), `revoke insert on outbox from treasury_app`); err != nil {
		t.Fatal(err)
	}
	if err := e.Acts.MarkUnverified(context.Background(), key); err == nil {
		t.Fatal("MarkUnverified succeeded without the outbox, want an error")
	}
	if s := e.Transfer(t, key).Status; s != "submitted" {
		t.Fatalf("status %s after the event failed, want submitted: status and event commit together", s)
	}
	requireEvents(t, e)

	if _, err := e.DB.Owner.Exec(context.Background(), `grant insert on outbox to treasury_app`); err != nil {
		t.Fatal(err)
	}
	markUnverified(t, e, key)
	if s := e.Transfer(t, key).Status; s != "unverified" {
		t.Fatalf("status %s, want unverified", s)
	}
	requireEvents(t, e, unverifiedEvent(key, "settlement", "2026-12-05"))
}
