// Package payout is the acquirer's side of a settled day (ADR 0127): once the watcher has seen the day's net arrive,
// network-sim pays each merchant its share in USDC from the settlement wallet, one transfer per merchant and day.
//
// Every transfer is signed and stored before it is broadcast, under one lock for every payer, so a second tick, a
// second process or a crash between the two never signs a key twice: a restart rebroadcasts the stored bytes, which the
// chain can include at most once (INV-7). Only a receipt of the row's own hash, ten blocks deep, finishes a payout.
package payout

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/watcher"
)

// payoutGas covers one ERC-20 transfer (about 52k); unused gas is not charged.
const payoutGas = 100_000

// currency is the settlement's: the advice and the net are in US dollars.
const currency = "USD"

// The statuses a payout row can hold. reverted, no_address and nothing_due are final and never resent.
const (
	statusPending    = "pending"
	statusSent       = "sent"
	statusConfirmed  = "confirmed"
	statusReverted   = "reverted"
	statusNoAddress  = "no_address"
	statusNothingDue = "nothing_due"
)

// Chain is the part of an Ethereum client the payer uses. *ethclient.Client satisfies it.
type Chain interface {
	BlockNumber(ctx context.Context) (uint64, error)
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	SuggestGasTipCap(ctx context.Context) (*big.Int, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) error
	TransactionByHash(ctx context.Context, hash common.Hash) (tx *types.Transaction, isPending bool, err error)
	TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error)
}

// Options are the token, the chain, the settlement wallet's key and each merchant's payout address.
type Options struct {
	Token     common.Address
	ChainID   int64
	Key       *ecdsa.PrivateKey
	Addresses map[string]common.Address
}

// Payer pays merchants for settled days. It is safe for concurrent use, across processes too.
type Payer struct {
	pool   *pgxpool.Pool
	q      *db.Queries
	chain  Chain
	clock  clock.Clock
	opts   Options
	wallet common.Address
	// AfterStore, when set, runs once for each newly stored transfer's key, after the commit and before any broadcast.
	// It is nil except under the after_payout_store crash point.
	AfterStore func(key string)
}

// New builds a Payer over pool (the network_sim_app role).
func New(pool *pgxpool.Pool, chain Chain, clk clock.Clock, opts Options) *Payer {
	return &Payer{pool: pool, q: db.New(pool), chain: chain, clock: clk, opts: opts, wallet: crypto.PubkeyToAddress(opts.Key.PublicKey)}
}

// Tick stores the payouts now due, runs AfterStore for each new transfer, then moves every open transfer on.
func (p *Payer) Tick(ctx context.Context) error {
	keys, err := p.Store(ctx)
	if err != nil {
		return err
	}
	if p.AfterStore != nil {
		for _, k := range keys {
			p.AfterStore(k)
		}
	}
	return p.Advance(ctx)
}

// Store records a payout for every merchant and settled day that has none, in one transaction under the payers' lock.
// A payout of zero or less is nothing_due and a merchant with no address is no_address; any other is signed here and
// stored pending with its nonce, hash and raw bytes. Nothing is broadcast. It returns the keys stored with a transfer.
func (p *Payer) Store(ctx context.Context) ([]string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := p.q.WithTx(tx)
	if err := q.LockPayouts(ctx); err != nil {
		return nil, err
	}
	due, err := q.ListDuePayouts(ctx)
	if err != nil {
		return nil, err
	}
	var (
		keys   []string
		signer *batchSigner
		now    = p.clock.Now()
	)
	for _, d := range due {
		a := Compute(d.CapturesMinor, d.RefundsMinor, d.InterchangeMinor)
		key := Key(d.MerchantID, d.BusinessDate)
		row := db.InsertPayoutParams{
			MerchantID: d.MerchantID, BusinessDate: d.BusinessDate, Currency: currency,
			CapturesMinor: a.CapturesMinor, RefundsMinor: a.RefundsMinor, InterchangeMinor: a.InterchangeMinor,
			FeeMinor: a.FeeMinor, PayoutMinor: a.PayoutMinor, Now: now,
		}
		to, hasAddress := p.opts.Addresses[d.MerchantID]
		switch {
		case a.PayoutMinor <= 0:
			row.Status = statusNothingDue
		case !hasAddress:
			row.Status = statusNoAddress
		default:
			if signer == nil {
				if signer, err = p.newBatchSigner(ctx, q); err != nil {
					return nil, err
				}
			}
			signed, err := signer.sign(to, a.PayoutMinor)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			raw, err := signed.MarshalBinary()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			address, hash, nonce := to.Hex(), signed.Hash().Hex(), int64(signed.Nonce()) //nolint:gosec // a wallet nonce
			row.Status, row.PayoutAddress, row.Nonce, row.TxHash, row.RawTx = statusPending, &address, &nonce, &hash, raw
			keys = append(keys, key)
		}
		// Under the lock no other payer can have stored the key; a miss would leave a signed nonce unused, so give up.
		n, err := q.InsertPayout(ctx, row)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if n != 1 {
			return nil, fmt.Errorf("%s: already stored", key)
		}
		slog.Info("network-sim: payout stored", "key", key, "status", row.Status, "payout_minor", a.PayoutMinor)
	}
	return keys, tx.Commit(ctx)
}

// batchSigner signs one Store's transfers: consecutive nonces from the higher of the wallet's pending nonce and the
// stored ones, and fees fixed for the batch.
type batchSigner struct {
	opts        Options
	nonce       uint64
	tip, maxFee *big.Int
}

func (p *Payer) newBatchSigner(ctx context.Context, q *db.Queries) (*batchSigner, error) {
	chainNonce, err := p.chain.PendingNonceAt(ctx, p.wallet)
	if err != nil {
		return nil, fmt.Errorf("pending nonce: %w", err)
	}
	stored, err := q.NextPayoutNonce(ctx)
	if err != nil {
		return nil, err
	}
	head, err := p.chain.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("head: %w", err)
	}
	if head.BaseFee == nil {
		return nil, errors.New("the chain has no base fee: EIP-1559 is required")
	}
	tip, err := p.chain.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, fmt.Errorf("gas tip: %w", err)
	}
	// shortcut: fees are fixed at signing, fine on Anvil; a public chain needs fee bumping of a stuck transfer.
	maxFee := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tip)
	return &batchSigner{opts: p.opts, nonce: max(chainNonce, uint64(stored)), tip: tip, maxFee: maxFee}, nil //nolint:gosec // never negative
}

func (s *batchSigner) sign(to common.Address, payoutMinor int64) (*types.Transaction, error) {
	base, err := baseUnits(payoutMinor)
	if err != nil {
		return nil, err
	}
	data, err := usdc.PackTransfer(to, base)
	if err != nil {
		return nil, err
	}
	chainID := big.NewInt(s.opts.ChainID)
	signed, err := types.SignNewTx(s.opts.Key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, Nonce: s.nonce, GasTipCap: s.tip, GasFeeCap: s.maxFee, Gas: payoutGas,
		To: &s.opts.Token, Value: new(big.Int), Data: data,
	})
	if err != nil {
		return nil, err
	}
	s.nonce++
	return signed, nil
}

// Advance moves each open payout on, in nonce order. A row that fails stays as it is for the next tick; the others
// still move. The errors come back joined.
func (p *Payer) Advance(ctx context.Context) error {
	open, err := p.q.ListOpenPayouts(ctx)
	if err != nil || len(open) == 0 {
		return err
	}
	head, err := p.chain.BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("block number: %w", err)
	}
	var errs []error
	for _, row := range open {
		if err := p.advance(ctx, row, head); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", Key(row.MerchantID, row.BusinessDate), err))
		}
	}
	return errors.Join(errs...)
}

// advance reads the receipt of the row's own hash: ten blocks deep it finishes the row, shallower it only marks it
// sent. With no receipt, a transaction the node knows is sent; an unknown one is rebroadcast from the stored bytes. A
// send error counts for nothing: only a lookup of the row's own hash shows the transfer is out.
func (p *Payer) advance(ctx context.Context, row db.Payout, head uint64) error {
	hash := common.HexToHash(*row.TxHash)
	receipt, err := p.chain.TransactionReceipt(ctx, hash)
	switch {
	case err == nil:
		// shortcut: the receipt's block hash is not re-checked after ten blocks, fine on Anvil; a public chain needs a
		// reorg check before a payout is final.
		if block := receipt.BlockNumber.Uint64(); head+1 >= block+watcher.Confirmations {
			return p.finish(ctx, row, receipt)
		}
		return p.markSent(ctx, row)
	case !errors.Is(err, ethereum.NotFound):
		return fmt.Errorf("receipt: %w", err)
	}
	known, err := p.known(ctx, hash)
	if err != nil {
		return err
	}
	if known {
		return p.markSent(ctx, row)
	}
	var stored types.Transaction
	if err := stored.UnmarshalBinary(row.RawTx); err != nil {
		return fmt.Errorf("stored transfer: %w", err)
	}
	sendErr := p.chain.SendTransaction(ctx, &stored)
	if sendErr == nil {
		return p.markSent(ctx, row)
	}
	// Two payers may broadcast the same bytes at once and one hears "already known": the hash decides, not the error.
	known, err = p.known(ctx, hash)
	if err != nil {
		return errors.Join(fmt.Errorf("broadcast: %w", sendErr), err)
	}
	if known {
		return p.markSent(ctx, row)
	}
	return fmt.Errorf("broadcast: %w", sendErr)
}

// known says whether the node has the transaction, pending or mined.
func (p *Payer) known(ctx context.Context, hash common.Hash) (bool, error) {
	_, _, err := p.chain.TransactionByHash(ctx, hash)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ethereum.NotFound):
		return false, nil
	}
	return false, fmt.Errorf("transaction lookup: %w", err)
}

func (p *Payer) markSent(ctx context.Context, row db.Payout) error {
	if row.Status != statusPending {
		return nil
	}
	return p.q.MarkPayoutSent(ctx, db.MarkPayoutSentParams{Now: p.clock.Now(), MerchantID: row.MerchantID, BusinessDate: row.BusinessDate})
}

func (p *Payer) finish(ctx context.Context, row db.Payout, receipt *types.Receipt) error {
	status := statusConfirmed
	if receipt.Status != types.ReceiptStatusSuccessful {
		status = statusReverted
		slog.Error("network-sim: payout transfer reverted; it is final and never resent", "key", Key(row.MerchantID, row.BusinessDate), "tx", *row.TxHash)
	}
	block := int64(receipt.BlockNumber.Uint64()) //nolint:gosec // a block number
	return p.q.FinishPayout(ctx, db.FinishPayoutParams{
		Status: status, BlockNumber: &block, Now: p.clock.Now(), MerchantID: row.MerchantID, BusinessDate: row.BusinessDate,
	})
}
