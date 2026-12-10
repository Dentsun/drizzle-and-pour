// Package watcher is how the network checks that it was paid (ADR 0069): it reads the token's Transfer logs to its own
// settlement wallet and marks a closed day settled when a transfer of exactly that day's net arrives. It never asks
// Drizzle; Drizzle saying it paid is not proof.
package watcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

// Confirmations is how many blocks deep, the log's own included, a transfer must be before the network counts it.
const Confirmations = 10

// pollTimeout bounds one poll, so a hung RPC cannot hold a pool connection and the cursor lock for good.
const pollTimeout = 30 * time.Second

// Chain is the part of an Ethereum client the watcher uses. *ethclient.Client satisfies it.
type Chain interface {
	BlockNumber(ctx context.Context) (uint64, error)
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
}

// Watcher polls the chain for payments to one wallet. It is safe for concurrent use: the scan cursor's row lock
// serializes polls, so two network-sim processes can share a database.
type Watcher struct {
	pool   *pgxpool.Pool
	q      *db.Queries
	chain  Chain
	token  common.Address
	wallet common.Address
	clock  clock.Clock
}

// New builds a Watcher over pool (the network_sim_app role).
func New(pool *pgxpool.Pool, chain Chain, token, wallet common.Address, clk clock.Clock) *Watcher {
	return &Watcher{pool: pool, q: db.New(pool), chain: chain, token: token, wallet: wallet, clock: clk}
}

// Run polls every interval until ctx ends, and after each poll runs each then step in order, each with its own
// timeout: a step that acts on a settled day runs right after the poll that may have settled it. A failed poll or step
// is logged and tried again on the next round: the chain may not be up yet.
func (w *Watcher) Run(ctx context.Context, every time.Duration, then ...func(context.Context) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for _, step := range append([]func(context.Context) error{w.Poll}, then...) {
			sctx, cancel := context.WithTimeout(ctx, pollTimeout)
			err := step(sctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				// A transport error's text holds the request URL, and a keyed RPC URL carries the key in its path.
				var urlErr *url.Error
				if errors.As(err, &urlErr) {
					err = fmt.Errorf("chain unreachable: %s: %w", urlErr.Op, urlErr.Err)
				}
				slog.Warn("network-sim: settlement watcher", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll stores the new confirmed transfers to the wallet and then matches every unmatched one to a closed day. Logs are
// unique on (tx_hash, log_index), so a rescan changes nothing. It scans from block 0 on first use.
// shortcut: one eth_getLogs for the whole range, fine for a local chain; give it a start block and chunks before pointing
// it at a public one.
func (w *Watcher) Poll(ctx context.Context) error {
	head, err := w.chain.BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("block number: %w", err)
	}
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := w.q.WithTx(tx)

	next, err := q.LockSettlementScan(ctx)
	if err != nil {
		return err
	}
	if head+1 >= Confirmations {
		if confirmed := head + 1 - Confirmations; uint64(next) <= confirmed { //nolint:gosec // the cursor is never negative
			if err := w.scan(ctx, q, uint64(next), confirmed); err != nil { //nolint:gosec // as above
				return err
			}
			if err := q.SetSettlementScan(ctx, int64(confirmed+1)); err != nil { //nolint:gosec // a block number
				return err
			}
		}
	}
	ids, err := q.ListUnmatchedSettlements(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := q.MatchSettlement(ctx, id); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (w *Watcher) scan(ctx context.Context, q *db.Queries, from, to uint64) error {
	logs, err := w.chain.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: []common.Address{w.token},
		Topics:    [][]common.Hash{{usdc.TransferTopic()}, nil, {common.BytesToHash(w.wallet.Bytes())}},
	})
	if err != nil {
		return fmt.Errorf("filter logs %d-%d: %w", from, to, err)
	}
	for _, l := range logs {
		if l.Removed {
			continue
		}
		_, _, base, err := usdc.UnpackTransferLog(l)
		if err != nil {
			// An amount beyond int64 (anyone can mint) can never equal a day's net, so skip it rather than halt the cursor.
			slog.Warn("network-sim: settlement watcher skipped an unreadable transfer", "tx", l.TxHash, "log_index", l.Index, "err", err)
			continue
		}
		if err := q.InsertSettlement(ctx, db.InsertSettlementParams{
			TxHash: l.TxHash.Hex(), LogIndex: int32(l.Index), BlockNumber: int64(l.BlockNumber), //nolint:gosec // bounded by the chain
			AmountBase: base, Now: w.clock.Now(),
		}); err != nil {
			return err
		}
	}
	return nil
}
