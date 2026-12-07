package transfer

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"go.temporal.io/sdk/temporal"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

// keySigner stands in for the node: it signs whatever it is asked with key, whoever from is.
type keySigner struct{ key *ecdsa.PrivateKey }

func (k keySigner) SignUnlocked(_ context.Context, _ common.Address, tx *types.DynamicFeeTx) ([]byte, error) {
	signed, err := types.SignNewTx(k.key, types.LatestSignerForChainID(tx.ChainID), tx)
	if err != nil {
		return nil, err
	}
	return signed.MarshalBinary()
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rampRow(from common.Address) (db.Transfer, db.TransferAttempt) {
	return db.Transfer{IntentKey: "ramp:liq:2026-12-04", Kind: "ramp", FromAddress: from.Hex(), Nonce: 3, GasLimit: 100_000,
			CallTo: "0x5FbDB2315678afecb367f032d93F642f64180aa3", CallData: []byte{1, 2}},
		db.TransferAttempt{MaxFeePerGas: 2_000, MaxPriorityFeePerGas: 1}
}

func requireMismatch(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != ErrTypeMismatch || !appErr.NonRetryable() {
		t.Fatalf("err = %v, want a non-retryable %s", err, ErrTypeMismatch)
	}
}

func TestRamp_TransferSign_ProviderSignature_ReturnsTheAskedTransaction(t *testing.T) {
	k := newKey(t)
	provider := crypto.PubkeyToAddress(k.PublicKey)
	a := &Activities{Unlocked: keySigner{k}, ChainID: chain.LocalChainID}
	row, at := rampRow(provider)
	raw, err := a.signUnlocked(context.Background(), row, at)
	if err != nil {
		t.Fatal(err)
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil || !isAsked(tx, row, at, chain.LocalChainID) {
		t.Fatalf("signed %+v (%v), want the asked transaction", tx, err)
	}
}

func TestRamp_TransferSign_WrongSender_Mismatch(t *testing.T) {
	provider := crypto.PubkeyToAddress(newKey(t).PublicKey)
	a := &Activities{Unlocked: keySigner{newKey(t)}, ChainID: chain.LocalChainID}
	row, at := rampRow(provider)
	_, err := a.signUnlocked(context.Background(), row, at)
	requireMismatch(t, err)
}

func TestRamp_OtherChain_Refused(t *testing.T) {
	k := newKey(t)
	row, at := rampRow(crypto.PubkeyToAddress(k.PublicKey))
	_, err := (&Activities{Unlocked: keySigner{k}, ChainID: 1}).signUnlocked(context.Background(), row, at)
	requireMismatch(t, err)
	_, err = (&Activities{ChainID: chain.LocalChainID}).signUnlocked(context.Background(), row, at)
	requireMismatch(t, err)
}
