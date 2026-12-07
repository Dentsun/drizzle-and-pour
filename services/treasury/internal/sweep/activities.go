package sweep

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// ErrTypeNotSwept is a sweep that cannot finish: the deposit is not credited, the signer refused the authorization or
// signed another one, or the transfer ended without the authorization being used. The row stays as it is for an operator.
const ErrTypeNotSwept = "not_swept"

// Activities are the Sweep workflow's own steps. Their names must not clash with transfer.Activities': both register on
// one worker, by method name.
type Activities struct {
	Pool            *pgxpool.Pool
	Chain           chain.Adapter
	Signer          signerv1.SignerServiceClient
	Ledger          ledgerv1.LedgerServiceClient
	Clock           clock.Clock
	ChainID         uint64
	Treasury, Token common.Address
	Confirmations   int
}

// PrepareResult says whether the sweep has a treasury transaction to run.
type PrepareResult struct{ Transfer bool }

// PrepareSweep stores the sweep's transfer intent, once. An authorization already used on chain, or a sweep already
// posted, needs no transfer. Otherwise the deposit key signs the authorization: the request is fixed (key
// "auth:sweep:<ref>", value the full amount, valid from 0 to MaxInt64, nonce keccak256 of the intent key), so a retry
// gets the signer's stored signature and Plan sees the same intent.
func (a *Activities) PrepareSweep(ctx context.Context, ref string) (PrepareResult, error) {
	q := db.New(a.Pool)
	d, addr, err := load(ctx, q, ref)
	if err != nil {
		return PrepareResult{}, err
	}
	if d.Status == "swept" {
		return PrepareResult{}, nil
	}
	if d.Status != "credited" {
		return PrepareResult{}, notSwept("deposit %s is %s, not credited", ref, d.Status)
	}
	key := IntentKey(ref)
	if _, err := q.GetTransfer(ctx, key); err == nil {
		return PrepareResult{Transfer: true}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return PrepareResult{}, err
	}
	from := common.HexToAddress(addr.Address)
	head, err := a.Chain.Head(ctx)
	if err != nil {
		return PrepareResult{}, err
	}
	used, err := a.Chain.AuthorizationUsed(ctx, from, authNonce(ref), head)
	if err != nil {
		return PrepareResult{}, err
	}
	if used {
		return PrepareResult{}, nil
	}
	auth := usdc.Authorization{From: from, To: a.Treasury, Value: d.AmountBase, ValidAfter: 0, ValidBefore: math.MaxInt64, Nonce: authNonce(ref)}
	resp, err := a.Signer.SignTransferAuthorization(ctx, &signerv1.SignTransferAuthorizationRequest{
		IdempotencyKey: authKey(key), KeyLabel: addr.KeyLabel, From: from.Hex(), To: a.Treasury.Hex(), ValueBase: auth.Value,
		ValidAfter: 0, ValidBefore: math.MaxInt64, Nonce: auth.Nonce.Bytes(),
	})
	if status.Code(err) == codes.PermissionDenied {
		return PrepareResult{}, temporal.NewNonRetryableApplicationError("signer refused the authorization of "+key, ErrTypeNotSwept, err)
	}
	if err != nil {
		return PrepareResult{}, err
	}
	sig, err := a.checkSigned(auth, resp.GetSignature())
	if err != nil {
		return PrepareResult{}, temporal.NewNonRetryableApplicationError(fmt.Sprintf("authorization of %s: %v", key, err), ErrTypeNotSwept, nil)
	}
	in, err := transfer.SweepIntent(key, a.Treasury, a.Token, auth, sig, a.Clock.Now())
	if err != nil {
		return PrepareResult{}, err
	}
	if _, err := transfer.Plan(ctx, a.Pool, a.Chain, in); err != nil {
		if errors.Is(err, transfer.ErrIntentMismatch) {
			return PrepareResult{}, temporal.NewNonRetryableApplicationError(err.Error(), ErrTypeNotSwept, nil)
		}
		return PrepareResult{}, err
	}
	return PrepareResult{Transfer: true}, nil
}

// checkSigned is the authorization's version of transfer's isAsked: the signature must be well formed and recover to
// the deposit address over this exact authorization, or the token would refuse it.
func (a *Activities) checkSigned(auth usdc.Authorization, raw []byte) (usdc.Signature, error) {
	sig, err := usdc.SignatureFromBytes(raw)
	if err != nil {
		return usdc.Signature{}, err
	}
	digest, err := usdc.TransferAuthorizationDigest(usdc.NewDomain(int64(a.ChainID), a.Token), auth) //nolint:gosec // G115: a chain ID fits int64
	if err != nil {
		return usdc.Signature{}, err
	}
	rsv := append([]byte(nil), raw...)
	rsv[64] -= 27 // SigToPub wants v 0 or 1; the token wants 27 or 28
	pub, err := crypto.SigToPub(digest[:], rsv)
	if err != nil {
		return usdc.Signature{}, err
	}
	if crypto.PubkeyToAddress(*pub) != auth.From {
		return usdc.Signature{}, errors.New("the signature does not recover to the deposit address")
	}
	return sig, nil
}

// FinishSweep posts the sweep once its authorization is used on chain at the confirmed height, whoever submitted it:
// the authorization fixes from, to and value, so a used nonce proves exactly that movement. Then, in one transaction,
// the row becomes swept and sweep.confirmed is written. Not used yet is a retryable ErrTypePending; not used and the
// transfer failed or cancelled is a non-retryable ErrTypeNotSwept, with nothing posted.
func (a *Activities) FinishSweep(ctx context.Context, ref string) error {
	q := db.New(a.Pool)
	d, addr, err := load(ctx, q, ref)
	if err != nil {
		return err
	}
	if d.Status == "swept" {
		return nil
	}
	if d.Status != "credited" || d.BlockTime == nil {
		return notSwept("deposit %s is %s, not credited", ref, d.Status)
	}
	key := IntentKey(ref)
	head, err := a.Chain.Head(ctx)
	if err != nil {
		return err
	}
	used, err := a.Chain.AuthorizationUsed(ctx, common.HexToAddress(addr.Address), authNonce(ref), transfer.ConfirmedHeight(head, a.Confirmations))
	if err != nil {
		return err
	}
	t, err := q.GetTransfer(ctx, key)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !used {
		if found && (t.Status == "failed" || t.Status == "cancelled") {
			return notSwept("%s is %s and its authorization was never used", key, t.Status)
		}
		return temporal.NewApplicationError(key+" is not confirmed yet", transfer.ErrTypePending)
	}
	reference, err := structpb.NewStruct(map[string]any{"deposit_tx_hash": d.TxHash, "deposit_log_index": d.LogIndex})
	if err != nil {
		return err
	}
	if _, err := a.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key, Type: "sweep", BusinessDate: d.BlockTime.UTC().Format("2006-01-02"), Reference: reference,
		Entries: []*ledgerv1.Entry{
			{AccountCode: "treasury_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: d.CreditedMinor},
			{AccountCode: "deposit_usdc", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: d.CreditedMinor},
		},
	}); err != nil {
		return err
	}
	ev := &eventsv1.SweepConfirmed{AccountId: addr.AccountID, IntentKey: key, DepositTxHash: d.TxHash, DepositLogIndex: d.LogIndex, AmountBase: d.AmountBase}
	if found && t.Status == "confirmed" && t.BlockNumber != nil {
		ev.TxHash, ev.BlockNumber = t.TxHash, uint64(*t.BlockNumber) //nolint:gosec // G115: checked non-negative by the schema
	}
	now := a.Clock.Now()
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		_, err := db.New(tx).MarkSwept(ctx, db.MarkSweptParams{Now: now, TxHash: d.TxHash, LogIndex: d.LogIndex})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		env, err := outbox.Enveloped("deposit", ref, "sweep.confirmed", now, otel.Traceparent(ctx), ev)
		if err != nil {
			return err
		}
		return outbox.Insert(ctx, tx, env)
	})
}

// authKey is the signer idempotency key of the authorization. It must differ from the transfer's "<intent_key>:<n>"
// keys: the signer shares one key space across its methods and refuses a key used by another one (KEY_REUSED).
func authKey(intentKey string) string { return "auth:" + intentKey }

// authNonce is the authorization's EIP-3009 nonce: keccak256 of the intent key, so it is fixed by the deposit.
func authNonce(ref string) common.Hash { return crypto.Keccak256Hash([]byte(IntentKey(ref))) }

// ParseRef splits a deposit ref "<tx_hash>:<log_index>".
func ParseRef(ref string) (txHash string, logIndex int32, err error) {
	i := strings.LastIndexByte(ref, ':')
	if i < 0 {
		return "", 0, fmt.Errorf("sweep: ref %q is not <tx_hash>:<log_index>", ref)
	}
	n, err := strconv.ParseInt(ref[i+1:], 10, 32)
	if err != nil || n < 0 {
		return "", 0, fmt.Errorf("sweep: ref %q is not <tx_hash>:<log_index>", ref)
	}
	return ref[:i], int32(n), nil
}

// Ref is a deposit's "<tx_hash>:<log_index>".
func Ref(txHash string, logIndex int32) string { return fmt.Sprintf("%s:%d", txHash, logIndex) }

func load(ctx context.Context, q *db.Queries, ref string) (db.Deposit, db.DepositAddress, error) {
	txHash, logIndex, err := ParseRef(ref)
	if err != nil {
		return db.Deposit{}, db.DepositAddress{}, temporal.NewNonRetryableApplicationError(err.Error(), ErrTypeNotSwept, nil)
	}
	d, err := q.GetDeposit(ctx, db.GetDepositParams{TxHash: txHash, LogIndex: logIndex})
	if err != nil {
		return db.Deposit{}, db.DepositAddress{}, fmt.Errorf("sweep: deposit %s: %w", ref, err)
	}
	addr, err := q.GetDepositAddressByAddress(ctx, d.Address)
	if err != nil {
		return db.Deposit{}, db.DepositAddress{}, fmt.Errorf("sweep: deposit address of %s: %w", ref, err)
	}
	return d, addr, nil
}

func notSwept(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), ErrTypeNotSwept, nil)
}
