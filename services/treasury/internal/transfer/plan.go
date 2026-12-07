package transfer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

// Fixed gas limits: an estimate fails for a transfer that will revert, and a revert must still be mined to be final.
const (
	tokenCallGas = 100_000
	cancelGas    = 21_000
)

// ErrIntentMismatch is a known intent key asked for with another kind, recipient or amount.
var ErrIntentMismatch = errors.New("transfer: the intent key was used for another transfer")

// ErrSettlementOpen is a new settlement intent for a business date while another of its intents can still confirm
// (any status but failed or cancelled): at most one settlement per business day confirms.
var ErrSettlementOpen = errors.New("transfer: another settlement intent of this business date can still confirm")

// ErrChain wraps a failed chain read, so a caller can answer Unavailable.
var ErrChain = errors.New("transfer: chain unavailable")

// Intent is one transfer to store: what it moves (From, To, AmountBase) and the call that does it (CallTo, CallData,
// GasLimit), fixed now so every attempt signs the same call. Addresses are compared and stored checksummed.
type Intent struct {
	Key        string
	Kind       string
	From, To   common.Address
	AmountBase int64
	CallTo     common.Address
	CallData   []byte
	GasLimit   int64
	PlannedAt  time.Time
}

// Settlement is the intent of a settlement: base units of token from treasury to to.
func Settlement(key string, treasury, token, to common.Address, base int64, at time.Time) (Intent, error) {
	data, err := usdc.PackTransfer(to, base)
	if err != nil {
		return Intent{}, err
	}
	return Intent{Key: key, Kind: "settlement", From: treasury, To: to, AmountBase: base, CallTo: token, CallData: data,
		GasLimit: tokenCallGas, PlannedAt: at}, nil
}

// SweepIntent is the intent of a sweep: treasury sends, and pays the gas for, transferWithAuthorization moving the
// authorization's value from the deposit address to treasury. From is treasury because treasury signs the transaction
// and its nonce is the one allocated; the deposit address appears only in the call data.
func SweepIntent(key string, treasury, token common.Address, auth usdc.Authorization, sig usdc.Signature, at time.Time) (Intent, error) {
	data, err := usdc.PackTransferWithAuthorization(auth, sig)
	if err != nil {
		return Intent{}, err
	}
	return Intent{Key: key, Kind: "sweep", From: treasury, To: treasury, AmountBase: auth.Value, CallTo: token, CallData: data,
		GasLimit: tokenCallGas, PlannedAt: at}, nil
}

// RampIntent is the intent of a Ramp order's provider transfer: base units of token from the provider to treasury. The
// provider is the sender, so its own nonce is the one allocated.
func RampIntent(key string, provider, token, treasury common.Address, base int64, at time.Time) (Intent, error) {
	data, err := usdc.PackTransfer(treasury, base)
	if err != nil {
		return Intent{}, err
	}
	return Intent{Key: key, Kind: "ramp", From: provider, To: treasury, AmountBase: base, CallTo: token, CallData: data,
		GasLimit: tokenCallGas, PlannedAt: at}, nil
}

// Plan stores the intent with the next nonce of its sender and returns its row; a repeat of the same intent returns
// the stored row and uses no nonce. The nonce row is locked in the same transaction as the insert, so concurrent
// plans get consecutive nonces with no gap and no reuse. The chain's pending nonce is read first, outside the
// transaction, and only on the sender's first use, the only time it seeds the counter; a repeat of a stored intent
// never needs the chain.
func Plan(ctx context.Context, pool *pgxpool.Pool, c chain.Adapter, in Intent) (db.Transfer, error) {
	from := in.From.Hex()
	seeded, err := db.New(pool).NonceSeeded(ctx, from)
	if err != nil {
		return db.Transfer{}, err
	}
	var pending uint64
	if !seeded {
		if pending, err = c.PendingNonce(ctx, in.From); err != nil {
			return db.Transfer{}, fmt.Errorf("%w: pending nonce: %w", ErrChain, err)
		}
	}
	var row db.Transfer
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.SeedNonce(ctx, db.SeedNonceParams{Address: from, NextNonce: int64(pending), Now: in.PlannedAt}); err != nil { //nolint:gosec // G115: a nonce never reaches 2^63
			return err
		}
		next, err := q.LockNonce(ctx, from)
		if err != nil {
			return err
		}
		row, err = q.GetTransfer(ctx, in.Key)
		if err == nil {
			if row.Kind != in.Kind || row.ToAddress != in.To.Hex() || row.AmountBase != in.AmountBase {
				return ErrIntentMismatch
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// LockNonce serialises every plan of this sender, so no two intents of one date pass this check together.
		// Pour retries only after a failed or cancelled transfer, so only a bug reaches it.
		if date, ok := SettlementDate(in.Key); ok && in.Kind == "settlement" {
			open, err := q.CountOpenSettlements(ctx, settlementkey.Key(date, 1))
			if err != nil {
				return err
			}
			if open > 0 {
				return ErrSettlementOpen
			}
		}
		row, err = q.InsertTransfer(ctx, db.InsertTransferParams{
			IntentKey: in.Key, Kind: in.Kind, FromAddress: from, ToAddress: in.To.Hex(), AmountBase: in.AmountBase,
			Nonce: next, CallTo: in.CallTo.Hex(), CallData: in.CallData, GasLimit: in.GasLimit, Now: in.PlannedAt,
		})
		if err != nil {
			return err
		}
		return q.SetNextNonce(ctx, db.SetNextNonceParams{Address: from, NextNonce: next + 1, Now: in.PlannedAt})
	})
	return row, err
}
