//go:build integration

package transfer_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func cancelUnverified(e *treasurytest.Env) (db.Transfer, error) {
	return transfer.CancelUnverified(context.Background(), e.Pool, e.Chain, e.Clock, e.Acts.Confirmations, key)
}

func requireStatus(t *testing.T, e *treasurytest.Env, k, want string) db.Transfer {
	t.Helper()
	row := e.Transfer(t, k)
	if row.Status != want {
		t.Fatalf("%s is %s, want %s", k, row.Status, want)
	}
	return row
}

// droppedAndCancelling makes key unverified with its only attempt gone from the node, then cancels it: the transfer is
// cancelling and its cancel is stored on the same nonce.
func droppedAndCancelling(t *testing.T, e *treasurytest.Env, to common.Address) (db.Transfer, transfer.Attempt) {
	t.Helper()
	row, at := e.Unverified(t, key, to, 300)
	e.Anvil.DropTx(common.HexToHash(at.TxHash))
	got, err := cancelUnverified(e)
	if err != nil || got.Status != transfer.Cancelling {
		t.Fatalf("CancelUnverified = %s, %v, want cancelling", got.Status, err)
	}
	return row, at
}

func cancelledByOperator() treasurytest.Event {
	return treasurytest.Event{AggregateID: key, Type: "transfer.failed", Payload: &eventsv1.TransferFailed{
		IntentKey: key, Reason: "cancelled_by_operator", CancelIntentKey: "cancel:" + key, Kind: "settlement", BusinessDate: "2026-12-05",
	}}
}

func TestCancelUnverified_HashConfirmed_BecomesConfirmed(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	planned, at := e.Unverified(t, key, to, 300)
	e.Anvil.Mine(10)

	got, err := cancelUnverified(e)
	if err != nil || got.Status != "confirmed" {
		t.Fatalf("CancelUnverified = %s, %v, want confirmed", got.Status, err)
	}
	if got.TxHash != at.TxHash || got.Confirmations != 10 || got.BlockNumber == nil {
		t.Fatalf("row %+v, want the mined hash %s with its block and 10 confirmations", got, at.TxHash)
	}
	if n := cancelRows(t, e, key); n != 0 {
		t.Fatalf("%d cancel rows, want none", n)
	}
	requireEvents(t, e, unverifiedEvent(key, "settlement", "2026-12-05"),
		treasurytest.Event{AggregateID: key, Type: "transfer.confirmed", Payload: &eventsv1.TransferConfirmed{
			IntentKey: key, Kind: "settlement", From: e.Treasury.Hex(), To: to.Hex(), AmountBase: 3_000_000,
			Nonce: uint64(planned.Nonce), TxHash: at.TxHash, BlockNumber: uint64(*got.BlockNumber), //nolint:gosec // G115: a test chain's height
		}})
}

func TestCancelUnverified_NoneMined_CancelsNonce(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	planned, _ := droppedAndCancelling(t, e, to)
	cancelKey := "cancel:" + key
	c := requireStatus(t, e, cancelKey, "intent")
	if c.Kind != "cancel" || c.Nonce != planned.Nonce || c.AmountBase != 0 {
		t.Fatalf("cancel row %+v, want a zero-value cancel on nonce %d", c, planned.Nonce)
	}

	e.SignAndSubmit(t, cancelKey, 1)
	e.Anvil.Mine(10)
	oc := e.AwaitConfirm(t, cancelKey)
	if err := e.Acts.FinishResolve(context.Background(), key, transfer.Confirmed); err != nil {
		t.Fatal(err)
	}

	requireStatus(t, e, key, "cancelled")
	requireEvents(t, e, unverifiedEvent(key, "settlement", "2026-12-05"),
		treasurytest.Event{AggregateID: cancelKey, Type: "transfer.confirmed", Payload: &eventsv1.TransferConfirmed{
			IntentKey: cancelKey, Kind: "cancel", From: e.Treasury.Hex(), To: e.Treasury.Hex(), Nonce: uint64(planned.Nonce), //nolint:gosec // G115: nonces are non-negative
			TxHash: oc.TxHash, BlockNumber: oc.BlockNumber,
		}},
		cancelledByOperator())
	if got := e.ChainNonce(t); got != uint64(planned.Nonce)+1 { //nolint:gosec // G115: as above
		t.Fatalf("treasury nonce %d, want one transaction on nonce %d", got, planned.Nonce)
	}
	if got := e.Anvil.BalanceOf(to); got != 0 {
		t.Fatalf("the recipient holds %d base units, want 0", got)
	}
	original, cancel := e.Attempts(t, key), e.Attempts(t, cancelKey)
	last := original[len(original)-1]
	if cancel[0].MaxFeePerGas <= last.MaxFeePerGas || cancel[0].MaxPriorityFeePerGas <= last.MaxPriorityFeePerGas {
		t.Fatalf("cancel fees %d/%d, want strictly above the original's last %d/%d", cancel[0].MaxFeePerGas,
			cancel[0].MaxPriorityFeePerGas, last.MaxFeePerGas, last.MaxPriorityFeePerGas)
	}
}

func TestCancelUnverified_StillPending_Refused(t *testing.T) {
	e := treasurytest.Start(t)
	e.Unverified(t, key, recipient(t), 300)
	e.Anvil.Mine(3)
	if _, err := cancelUnverified(e); !errors.Is(err, transfer.ErrStillPending) {
		t.Fatalf("CancelUnverified: %v, want %v", err, transfer.ErrStillPending)
	}
	requireStatus(t, e, key, "unverified")
	if n := cancelRows(t, e, key); n != 0 {
		t.Fatalf("%d cancel rows, want none", n)
	}
}

func TestCancelUnverified_ForeignNonce_Refused(t *testing.T) {
	e := treasurytest.Start(t)
	_, at := e.Unverified(t, key, recipient(t), 300)
	e.Anvil.DropTx(common.HexToHash(at.TxHash))
	e.SendToken(t, e.Treasury, recipient(t), 1) // another transaction from the treasury key takes the nonce
	e.Anvil.Mine(10)
	signed := e.Signer.Signings()

	if _, err := cancelUnverified(e); !errors.Is(err, transfer.ErrNonceUsed) {
		t.Fatalf("CancelUnverified: %v, want %v", err, transfer.ErrNonceUsed)
	}
	requireStatus(t, e, key, "unverified")
	if n := cancelRows(t, e, key); n != 0 || e.Signer.Signings() != signed {
		t.Fatalf("%d cancel rows and %d new signings, want none", n, e.Signer.Signings()-signed)
	}
}

func TestCancelUnverified_OriginalMinedDuringCancel_OriginalStands(t *testing.T) {
	e := treasurytest.Start(t)
	to := recipient(t)
	_, at := droppedAndCancelling(t, e, to)
	cancelKey := "cancel:" + key

	if _, err := e.Acts.Sign(context.Background(), cancelKey, 1); err != nil {
		t.Fatal(err)
	}
	if err := sendRaw(t, e, e.Attempts(t, key)[0].RawTx); err != nil {
		t.Fatalf("re-send the original: %v", err)
	}
	e.Anvil.Mine(10)
	if err := e.Acts.Submit(context.Background(), cancelKey, 1); err != nil {
		t.Fatalf("submit the cancel: %v", err)
	}
	o, err := e.Acts.Await(context.Background(), cancelKey)
	requireUnverifiedOutcome(t, o, err)
	markUnverified(t, e, cancelKey)
	if err := e.Acts.FinishResolve(context.Background(), key, transfer.Unverified); err != nil {
		t.Fatal(err)
	}

	if row := requireStatus(t, e, key, "confirmed"); row.TxHash != at.TxHash {
		t.Fatalf("confirmed with hash %s, want the original's %s", row.TxHash, at.TxHash)
	}
	if n := e.TokenTransfers(t, e.Treasury, to); n != 1 {
		t.Fatalf("%d token transfers from treasury to the recipient, want 1", n)
	}
	for _, ev := range e.Events(t) {
		if f, ok := ev.Payload.(*eventsv1.TransferFailed); ok && f.GetReason() == "cancelled_by_operator" {
			t.Fatalf("event %v, want no cancelled_by_operator: the original's result stands", ev)
		}
	}
}

func TestCancelUnverified_FinishResolveRetried_NoSecondEvent(t *testing.T) {
	e := treasurytest.Start(t)
	droppedAndCancelling(t, e, recipient(t))
	cancelKey := "cancel:" + key
	e.SignAndSubmit(t, cancelKey, 1)
	e.Anvil.Mine(10)
	e.AwaitConfirm(t, cancelKey)
	for range 2 { // the second is a retry after the commit
		if err := e.Acts.FinishResolve(context.Background(), key, transfer.Confirmed); err != nil {
			t.Fatal(err)
		}
	}
	requireStatus(t, e, key, "cancelled")
	var n int
	for _, ev := range e.Events(t) {
		if f, ok := ev.Payload.(*eventsv1.TransferFailed); ok && f.GetReason() == "cancelled_by_operator" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d cancelled_by_operator events, want 1", n)
	}
}
