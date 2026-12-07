package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

// KeyLabel is the signer label of the treasury key.
const KeyLabel = "treasury"

// Activities are the Transfer workflow's steps. Each is safe to retry: it reads what is stored before it acts.
type Activities struct {
	Pool   *pgxpool.Pool
	Chain  chain.Adapter
	Signer signerv1.SignerServiceClient
	// Unlocked signs ramp transfers as the mock provider, an account the local node holds unlocked; nil when the ramp
	// is off.
	Unlocked      chain.UnlockedSigner
	Clock         clock.Clock
	ChainID       uint64
	Confirmations int
	StuckAfter    time.Duration
	// ConfirmTimeout is how long after attempt 1's first send a transfer may stay unconfirmed before it ends unverified.
	ConfirmTimeout time.Duration
	// MaxAttempts is how many attempts a transfer may sign; a stuck last attempt ends it unverified.
	MaxAttempts int
	// AfterSend, when set, runs in Submit for a settlement once the node has the transaction and before it is recorded
	// as sent. It is nil except in the chaos test, which exits the process there.
	AfterSend func(intentKey string)
	// OnUnverified, when set, runs once for each transfer MarkUnverified moves to unverified, after the commit.
	OnUnverified func()
}

// Attempt is one stored signature of a transfer.
type Attempt struct {
	Attempt int
	TxHash  string
}

// Outcome verdicts Await returns. A pending transfer is not an outcome: Await returns ErrTypePending and is retried.
const (
	Confirmed  = "confirmed"
	Reverted   = "reverted"
	Stuck      = "stuck"
	Unverified = "unverified"
)

// Outcome is Await's final word on a transfer: confirmed or reverted at the configured confirmations (with the mined
// hash), stuck, or unverified, when treasury cannot check the transfer's result; Cause then says why.
type Outcome struct {
	Verdict       string
	TxHash        string
	BlockNumber   uint64
	Confirmations int
	Cause         string
}

// Sign signs attempt of the intent once and stores it. The attempt's fees are stored before the signer is asked, so a
// retry (say, after a lost reply) sends the signer the same request, and the signer, idempotent by the request key
// "<intent_key>:<attempt>", returns the signature it already made. A signed attempt is returned without asking the
// signer again. Attempt 1 pays the node's suggested fees; a later one bumps the previous attempt's (nextFees). A
// refusal is a non-retryable ErrTypeRefused; the signer's KEY_REUSED, or a signed transaction other than the one asked
// for, is a non-retryable ErrTypeMismatch. A ramp transfer is signed by the node as the provider instead
// (signUnlocked); its attempts are stored the same way.
func (a *Activities) Sign(ctx context.Context, intentKey string, attempt int) (Attempt, error) {
	q := db.New(a.Pool)
	n := int32(attempt) //nolint:gosec // G115: attempts stay tiny
	at, err := q.GetAttempt(ctx, db.GetAttemptParams{IntentKey: intentKey, Attempt: n})
	if errors.Is(err, pgx.ErrNoRows) {
		at, err = a.storeAttempt(ctx, q, intentKey, n)
	}
	if err != nil {
		return Attempt{}, err
	}
	if at.TxHash != nil {
		return Attempt{Attempt: attempt, TxHash: *at.TxHash}, nil
	}
	t, err := q.GetTransfer(ctx, intentKey)
	if err != nil {
		return Attempt{}, err
	}
	var raw []byte
	if t.Kind == "ramp" {
		raw, err = a.signUnlocked(ctx, t, at)
	} else {
		raw, err = a.signWithSigner(ctx, t, at, attempt)
	}
	if err != nil {
		return Attempt{}, err
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return Attempt{}, fmt.Errorf("transfer: signer returned an undecodable transaction: %w", err)
	}
	if !isAsked(tx, t, at, a.ChainID) {
		return Attempt{}, temporal.NewNonRetryableApplicationError("signer returned another transaction than asked for "+intentKey, ErrTypeMismatch, nil)
	}
	hash := tx.Hash().Hex()
	now := a.Clock.Now()
	err = pgx.BeginFunc(ctx, a.Pool, func(dbtx pgx.Tx) error {
		q := db.New(dbtx)
		if err := q.SetSigned(ctx, db.SetSignedParams{RawTx: raw, TxHash: &hash, IntentKey: intentKey, Attempt: n}); err != nil {
			return err
		}
		return q.SetTxHash(ctx, db.SetTxHashParams{TxHash: hash, Now: now, IntentKey: intentKey})
	})
	if err != nil {
		return Attempt{}, err
	}
	return Attempt{Attempt: attempt, TxHash: hash}, nil
}

// signWithSigner asks the signer for the treasury key's signature of attempt. A refusal is a non-retryable
// ErrTypeRefused, the signer's KEY_REUSED a non-retryable ErrTypeMismatch.
func (a *Activities) signWithSigner(ctx context.Context, t db.Transfer, at db.TransferAttempt, attempt int) ([]byte, error) {
	resp, err := a.Signer.SignTransaction(ctx, &signerv1.SignTransactionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%d", t.IntentKey, attempt), KeyLabel: KeyLabel, ChainId: a.ChainID,
		Nonce: uint64(t.Nonce), To: t.CallTo, Data: t.CallData, GasLimit: uint64(t.GasLimit), //nolint:gosec // G115: checked non-negative by the schema
		MaxFeePerGas: at.MaxFeePerGas, MaxPriorityFeePerGas: at.MaxPriorityFeePerGas,
	})
	if status.Code(err) == codes.PermissionDenied {
		if signerReason(err) == signerv1.SignerReason_SIGNER_REASON_KEY_REUSED {
			return nil, temporal.NewNonRetryableApplicationError("signer key reused for "+t.IntentKey, ErrTypeMismatch, err)
		}
		return nil, temporal.NewNonRetryableApplicationError("signer refused "+t.IntentKey, ErrTypeRefused, err)
	}
	return resp.GetRawTx(), err
}

// signUnlocked has the node sign a ramp attempt as the provider, an account it holds unlocked, and returns the
// transaction's canonical encoding. Only Anvil's chain has such an account, so any other chain, a missing
// UnlockedSigner, or a signature by another account than the provider is a non-retryable ErrTypeMismatch.
func (a *Activities) signUnlocked(ctx context.Context, t db.Transfer, at db.TransferAttempt) ([]byte, error) {
	if a.Unlocked == nil || a.ChainID != chain.LocalChainID {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("ramp %s: unlocked signing is local only, chain %d", t.IntentKey, a.ChainID), ErrTypeMismatch, nil)
	}
	chainID := new(big.Int).SetUint64(a.ChainID)
	from, to := common.HexToAddress(t.FromAddress), common.HexToAddress(t.CallTo)
	raw, err := a.Unlocked.SignUnlocked(ctx, from, &types.DynamicFeeTx{
		ChainID: chainID, Nonce: uint64(t.Nonce), Gas: uint64(t.GasLimit), To: &to, Value: new(big.Int), Data: t.CallData, //nolint:gosec // G115: checked non-negative by the schema
		GasFeeCap: big.NewInt(at.MaxFeePerGas), GasTipCap: big.NewInt(at.MaxPriorityFeePerGas),
	})
	if err != nil {
		return nil, err
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("transfer: the node returned an undecodable transaction: %w", err)
	}
	if sender, err := types.Sender(types.LatestSignerForChainID(chainID), tx); err != nil || sender != from {
		return nil, temporal.NewNonRetryableApplicationError("the node signed "+t.IntentKey+" as another account than the provider", ErrTypeMismatch, err)
	}
	return tx.MarshalBinary()
}

// storeAttempt stores attempt n with its fees, not yet signed, and returns the stored row (the first one, if a
// concurrent retry stored it already).
func (a *Activities) storeAttempt(ctx context.Context, q *db.Queries, intentKey string, n int32) (db.TransferAttempt, error) {
	maxFee, tip, err := a.Chain.SuggestFees(ctx)
	if err != nil {
		return db.TransferAttempt{}, err
	}
	if n > 1 {
		prev, err := q.GetAttempt(ctx, db.GetAttemptParams{IntentKey: intentKey, Attempt: n - 1})
		if err != nil {
			return db.TransferAttempt{}, err
		}
		maxFee, tip = nextFees(fees{MaxFee: prev.MaxFeePerGas, Tip: prev.MaxPriorityFeePerGas}, fees{MaxFee: maxFee, Tip: tip})
	}
	// An operator's cancel replaces the transfer's signed attempts on the same nonce, which a node allows only for
	// higher fees. A refusal's cancel follows an attempt that was never signed, so it pays the node's fees.
	if original, ok := strings.CutPrefix(intentKey, cancelPrefix); ok && n == 1 {
		signed, err := q.ListAttempts(ctx, original)
		if err != nil {
			return db.TransferAttempt{}, err
		}
		if len(signed) > 0 {
			last := signed[len(signed)-1]
			maxFee, tip = nextFees(fees{MaxFee: last.MaxFeePerGas, Tip: last.MaxPriorityFeePerGas}, fees{MaxFee: maxFee, Tip: tip})
		}
	}
	if err := q.InsertAttempt(ctx, db.InsertAttemptParams{
		IntentKey: intentKey, Attempt: n, MaxFeePerGas: maxFee, MaxPriorityFeePerGas: tip, Now: a.Clock.Now(),
	}); err != nil {
		return db.TransferAttempt{}, err
	}
	return q.GetAttempt(ctx, db.GetAttemptParams{IntentKey: intentKey, Attempt: n})
}

// isAsked reports whether tx is exactly the transaction asked for: the intent's call on its nonce, on this chain, with
// no ETH value and the attempt's stored gas and fees, so the stored fees are what was sent.
func isAsked(tx *types.Transaction, t db.Transfer, at db.TransferAttempt, chainID uint64) bool {
	return tx.Nonce() == uint64(t.Nonce) && tx.To() != nil && tx.To().Hex() == t.CallTo && bytes.Equal(tx.Data(), t.CallData) && //nolint:gosec // G115: checked non-negative by the schema
		tx.Value().Sign() == 0 && tx.Gas() == uint64(t.GasLimit) && tx.ChainId().Cmp(new(big.Int).SetUint64(chainID)) == 0 && //nolint:gosec // G115: as above
		tx.GasFeeCap().Cmp(big.NewInt(at.MaxFeePerGas)) == 0 && tx.GasTipCap().Cmp(big.NewInt(at.MaxPriorityFeePerGas)) == 0
}

func signerReason(err error) signerv1.SignerReason {
	for _, d := range status.Convert(err).Details() {
		if se, ok := d.(*signerv1.SignerError); ok {
			return se.GetReason()
		}
	}
	return signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED
}

// Submit sends the stored bytes of attempt and marks the transfer submitted. A node that already has the transaction,
// or has mined its nonce, counts as sent.
func (a *Activities) Submit(ctx context.Context, intentKey string, attempt int) error {
	q := db.New(a.Pool)
	at, err := q.GetAttempt(ctx, db.GetAttemptParams{IntentKey: intentKey, Attempt: int32(attempt)}) //nolint:gosec // G115: attempts stay tiny
	if err != nil {
		return err
	}
	if err := a.Chain.Send(ctx, at.RawTx); err != nil {
		return err
	}
	if a.AfterSend != nil && strings.HasPrefix(intentKey, "settlement:") {
		a.AfterSend(intentKey)
	}
	now := a.Clock.Now()
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.MarkAttemptSubmitted(ctx, db.MarkAttemptSubmittedParams{Now: &now, IntentKey: intentKey, Attempt: at.Attempt}); err != nil {
			return err
		}
		return q.MarkSubmitted(ctx, db.MarkSubmittedParams{Now: now, IntentKey: intentKey})
	})
}

// Await looks at the chain once. It looks up a receipt for every stored hash and records the mined one's
// confirmations, so GetTransfer can read them from the database. Not final yet is a retryable ErrTypePending; with no
// receipt the latest raw transaction is sent again (after a reorg, the same bytes). It returns Stuck when no attempt
// is mined StuckAfter after the latest attempt was first sent. It returns Unverified when the transfer's nonce is used
// at the confirmed height by none of its hashes, when a final receipt's token Transfer log does not match the intent,
// when nothing is final ConfirmTimeout after attempt 1 was first sent, and when the MaxAttempts-th attempt is stuck.
func (a *Activities) Await(ctx context.Context, intentKey string) (Outcome, error) {
	q := db.New(a.Pool)
	t, err := q.GetTransfer(ctx, intentKey)
	if err != nil {
		return Outcome{}, err
	}
	attempts, err := q.ListAttempts(ctx, intentKey)
	if err != nil {
		return Outcome{}, err
	}
	if len(attempts) == 0 {
		return Outcome{}, fmt.Errorf("transfer: %s has no signed attempt", intentKey)
	}
	head, err := a.Chain.Head(ctx)
	if err != nil {
		return Outcome{}, err
	}
	confirmedNonce, err := a.Chain.NonceAt(ctx, common.HexToAddress(t.FromAddress), ConfirmedHeight(head, a.Confirmations))
	if err != nil {
		return Outcome{}, err
	}
	var receipt *types.Receipt
	var hash string
	for _, at := range attempts {
		if receipt, err = a.Chain.Receipt(ctx, common.HexToHash(*at.TxHash)); err != nil {
			return Outcome{}, err
		}
		if receipt != nil {
			hash = *at.TxHash
			break
		}
	}
	latest := attempts[len(attempts)-1]
	now := a.Clock.Now()
	// A crash between send and record leaves submitted_at unset: the wait then counts from now, never from zero.
	o := observation{
		Head: head, Nonce: uint64(t.Nonce), ConfirmedNonce: confirmedNonce, SubmittedAt: now, Now: now, //nolint:gosec // G115: checked non-negative by the schema
		FirstSubmittedAt: now, Attempts: len(attempts),
	}
	if latest.SubmittedAt != nil {
		o.SubmittedAt = *latest.SubmittedAt
	}
	if attempts[0].SubmittedAt != nil {
		o.FirstSubmittedAt = *attempts[0].SubmittedAt
	}
	if receipt != nil {
		o.Mined, o.Succeeded, o.Block = true, receipt.Status == types.ReceiptStatusSuccessful, receipt.BlockNumber.Uint64()
		block := receipt.BlockNumber.Int64()
		if err := q.RecordMined(ctx, db.RecordMinedParams{
			Confirmations: int32(confirmations(o.Block, head)), BlockNumber: &block, TxHash: hash, Now: now, IntentKey: intentKey, //nolint:gosec // G115: bounded by the chain's height
		}); err != nil {
			return Outcome{}, err
		}
	} else if err := q.ClearMined(ctx, db.ClearMinedParams{Now: now, IntentKey: intentKey}); err != nil {
		return Outcome{}, err
	}
	v := classify(o, a.Confirmations, a.StuckAfter)
	if waitExhausted(v, o, a.ConfirmTimeout, a.MaxAttempts) {
		return Outcome{Verdict: Unverified, Cause: fmt.Sprintf("not confirmed %s after its first send, with %d of %d attempts signed",
			now.Sub(o.FirstSubmittedAt), len(attempts), a.MaxAttempts)}, nil
	}
	switch v {
	case verdictPending:
		return Outcome{}, temporal.NewApplicationError(fmt.Sprintf("%s has %d of %d confirmations", intentKey, confirmations(o.Block, head), a.Confirmations), ErrTypePending)
	case verdictResubmit:
		if err := a.Chain.Send(ctx, latest.RawTx); err != nil {
			return Outcome{}, err
		}
		return Outcome{}, temporal.NewApplicationError(intentKey+" is not mined yet", ErrTypePending)
	case verdictStuck:
		return Outcome{Verdict: Stuck}, nil
	case verdictForeign:
		return Outcome{Verdict: Unverified, Cause: fmt.Sprintf("nonce %d was used by another transaction", t.Nonce)}, nil
	case verdictReverted:
		return Outcome{Verdict: Reverted, TxHash: hash, BlockNumber: o.Block, Confirmations: confirmations(o.Block, head)}, nil
	}
	if t.Kind == "settlement" || t.Kind == "sweep" || t.Kind == "ramp" {
		if err := checkTransferLog(t, receipt); err != nil {
			return Outcome{Verdict: Unverified, TxHash: hash, BlockNumber: o.Block, Confirmations: confirmations(o.Block, head), Cause: err.Error()}, nil
		}
	}
	return Outcome{Verdict: Confirmed, TxHash: hash, BlockNumber: o.Block, Confirmations: confirmations(o.Block, head)}, nil
}

// checkTransferLog requires exactly one token Transfer log, and that it moves the intent's amount from its sender to
// its recipient. A sweep's tokens leave the deposit address its authorization names, not the transaction's sender. It
// must always hold; a mismatch ends the transfer unverified.
func checkTransferLog(t db.Transfer, r *types.Receipt) error {
	sender := t.FromAddress
	if t.Kind == "sweep" {
		auth, _, err := usdc.UnpackTransferWithAuthorization(t.CallData)
		if err != nil {
			return fmt.Errorf("transfer: %s has call data that is not transferWithAuthorization: %w", t.IntentKey, err)
		}
		sender = auth.From.Hex()
	}
	var found int
	for _, l := range r.Logs {
		if l.Address.Hex() != t.CallTo || len(l.Topics) == 0 || l.Topics[0] != usdc.TransferTopic() {
			continue
		}
		found++
		from, to, base, err := usdc.UnpackTransferLog(*l)
		if err != nil || from.Hex() != sender || to.Hex() != t.ToAddress || base != t.AmountBase {
			return fmt.Errorf("transfer: %s mined a Transfer log that does not match the intent", t.IntentKey)
		}
	}
	if found != 1 {
		return fmt.Errorf("transfer: %s mined %d token Transfer logs, want 1", t.IntentKey, found)
	}
	return nil
}

// Confirm marks the transfer confirmed and writes transfer.confirmed in the same transaction. A retry after the
// commit changes nothing and writes no second event.
func (a *Activities) Confirm(ctx context.Context, intentKey string, o Outcome) error {
	now := a.Clock.Now()
	block := int64(o.BlockNumber) //nolint:gosec // G115: bounded by the chain's height
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.RecordMined(ctx, db.RecordMinedParams{
			Confirmations: int32(o.Confirmations), BlockNumber: &block, TxHash: o.TxHash, Now: now, IntentKey: intentKey, //nolint:gosec // G115: as above
		}); err != nil {
			return err
		}
		t, err := q.Finish(ctx, db.FinishParams{Status: Confirmed, Now: now, IntentKey: intentKey})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return publish(ctx, tx, intentKey, "transfer.confirmed", now, confirmedEvent(t, o.TxHash, o.BlockNumber))
	})
}

// confirmedEvent is the transfer.confirmed payload of t, mined as txHash in block.
func confirmedEvent(t db.Transfer, txHash string, block uint64) *eventsv1.TransferConfirmed {
	return &eventsv1.TransferConfirmed{
		IntentKey: t.IntentKey, Kind: t.Kind, From: t.FromAddress, To: t.ToAddress, AmountBase: t.AmountBase,
		Nonce: uint64(t.Nonce), TxHash: txHash, BlockNumber: block, //nolint:gosec // G115: checked non-negative by the schema
	}
}

// Fail marks a reverted transfer failed and writes transfer.failed{reverted}. Its nonce was used by the reverted
// transaction, so nothing is cancelled.
func (a *Activities) Fail(ctx context.Context, intentKey string) error {
	now := a.Clock.Now()
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		t, err := db.New(tx).Finish(ctx, db.FinishParams{Status: "failed", Now: now, IntentKey: intentKey})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return publish(ctx, tx, intentKey, "transfer.failed", now, &eventsv1.TransferFailed{
			IntentKey: intentKey, Reason: "reverted", Kind: t.Kind, BusinessDate: businessDate(intentKey, now),
		})
	})
}

// MarkUnverified ends a transfer whose outcome treasury cannot check: in one transaction the row becomes
// unverified and transfer.failed{unverified} is written. A retry after the commit changes nothing. Nothing is
// cancelled: an attempt may still be mined on the transfer's nonce.
func (a *Activities) MarkUnverified(ctx context.Context, intentKey string) error {
	now := a.Clock.Now()
	moved := false
	err := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		t, err := db.New(tx).Finish(ctx, db.FinishParams{Status: Unverified, Now: now, IntentKey: intentKey})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		moved = true
		return publish(ctx, tx, intentKey, "transfer.failed", now, &eventsv1.TransferFailed{
			IntentKey: intentKey, Reason: Unverified, Kind: t.Kind, BusinessDate: businessDate(intentKey, now),
		})
	})
	if err == nil && moved && a.OnUnverified != nil {
		a.OnUnverified()
	}
	return err
}

// Refuse records a signer refusal: in one transaction the intent becomes cancelled, the zero-value self-transfer
// "cancel:<intent_key>" is stored on the same nonce, and transfer.failed{refused} is written. It returns the cancel's
// key, also on a retry after the commit.
func (a *Activities) Refuse(ctx context.Context, intentKey string) (string, error) {
	cancelKey := cancelPrefix + intentKey
	now := a.Clock.Now()
	err := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		t, err := q.Finish(ctx, db.FinishParams{Status: "cancelled", Now: now, IntentKey: intentKey})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.InsertCancel(ctx, db.InsertCancelParams{
			IntentKey: cancelKey, Address: t.FromAddress, Nonce: t.Nonce, GasLimit: cancelGas, Now: now,
		}); err != nil {
			return err
		}
		return publish(ctx, tx, intentKey, "transfer.failed", now, &eventsv1.TransferFailed{
			IntentKey: intentKey, Reason: "refused", CancelIntentKey: cancelKey, Kind: t.Kind, BusinessDate: businessDate(intentKey, now),
		})
	})
	return cancelKey, err
}

func publish(ctx context.Context, tx pgx.Tx, intentKey, eventType string, at time.Time, payload proto.Message) error {
	ev, err := outbox.Enveloped("transfer", intentKey, eventType, at, otel.Traceparent(ctx), payload)
	if err != nil {
		return err
	}
	return outbox.Insert(ctx, tx, ev)
}
