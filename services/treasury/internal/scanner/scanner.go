// Package scanner is treasury's block scanner. Each tick it reads the token's Transfer logs to the deposit addresses and
// to treasury from its cursor, stores each log once, confirms or orphans the stored logs by their block hash, posts the
// confirmed ones to the ledger under a key derived from the log, and starts the sweep of each credited deposit. Every
// step reads what is stored before it acts, so a crash or a rescan credits a log once (INV-5).
package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
)

const (
	// maxBlocksPerTick bounds one eth_getLogs range: providers cap it.
	maxBlocksPerTick = 500
	// tickTimeout bounds one tick, so a hung chain or ledger call fails the tick instead of stalling the scanner.
	tickTimeout = 30 * time.Second
)

// Scanner turns on-chain inflows into deposits rows and ledger postings.
type Scanner struct {
	Pool           *pgxpool.Pool
	Chain          chain.Adapter
	Ledger         ledgerv1.LedgerServiceClient
	Sweeps         sweep.Starter
	TaskQueue      string
	Clock          clock.Clock
	ChainID        uint64
	Treasury       common.Address
	CapitalSources []common.Address
	// RampProvider is the mock ramp provider; its transfers to treasury are stored as kind ramp and never posted (the
	// Ramp workflow posts ramp_in). The zero address means the ramp is off.
	RampProvider  common.Address
	Confirmations int
}

// Run ticks every interval until ctx is done. A failed or timed-out tick is logged and the next one tries again.
func (s *Scanner) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		tickCtx, cancel := context.WithTimeout(ctx, tickTimeout)
		err := s.Tick(tickCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("treasury: scanner tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick makes one pass: scan new blocks (or, on the first tick, seed the cursor at the head and scan nothing, so a fresh
// treasury never replays history), confirm or orphan, post, then start sweeps. A sweep starts only for a credited row,
// so it always comes after the deposit's posting.
func (s *Scanner) Tick(ctx context.Context) error {
	head, err := s.Chain.Head(ctx)
	if err != nil {
		return err
	}
	q := db.New(s.Pool)
	// Read after the head, so an address created during this tick is scanned from the next one's range at the latest.
	list, err := q.ListDepositAddresses(ctx)
	if err != nil {
		return err
	}
	addrs := make(map[string]db.DepositAddress, len(list))
	for _, a := range list {
		addrs[a.Address] = a
	}
	seeded, err := s.scan(ctx, head, addrs)
	if err != nil || seeded {
		return err
	}
	if err := s.confirm(ctx, head, addrs); err != nil {
		return err
	}
	if err := s.post(ctx, addrs); err != nil {
		return err
	}
	return s.startSweeps(ctx)
}

// scan reads the logs after the cursor up to the head, at most maxBlocksPerTick blocks, and stores them. A cursor whose
// block hash is no longer canonical steps back by the confirmation count. The cursor moves in the same transaction as
// the inserts, and only when the last block's hash was the same before and after the logs were read.
func (s *Scanner) scan(ctx context.Context, head uint64, addrs map[string]db.DepositAddress) (seeded bool, err error) {
	q := db.New(s.Pool)
	chainID := int64(s.ChainID) //nolint:gosec // G115: a chain ID fits int64
	cur, err := q.GetCursor(ctx, chainID)
	if errors.Is(err, pgx.ErrNoRows) {
		h, err := s.Chain.BlockHeader(ctx, head)
		if err != nil {
			return false, err
		}
		return true, q.SeedCursor(ctx, db.SeedCursorParams{ChainID: chainID, LastBlock: int64(head), LastHash: h.Hash().Hex(), Now: s.Clock.Now()}) //nolint:gosec // G115: a block height fits int64
	}
	if err != nil {
		return false, err
	}
	last := uint64(cur.LastBlock) //nolint:gosec // G115: checked non-negative by the schema
	from := last + 1
	if last <= head {
		h, err := s.Chain.BlockHeader(ctx, last)
		if err != nil {
			return false, err
		}
		if h.Hash().Hex() != cur.LastHash {
			from = stepBack(last, s.Confirmations)
		}
	} else {
		from = stepBack(head, s.Confirmations) // the chain got shorter than the cursor: a reorg
	}
	if from > head {
		return false, nil
	}
	to := min(head, from+maxBlocksPerTick-1)
	before, err := s.Chain.BlockHeader(ctx, to)
	if err != nil {
		return false, err
	}
	// shortcut: one topic filter with every deposit address and providers cap topic list sizes; filter by token and
	// Transfer topic only and match recipients in memory when addresses grow.
	recipients := []common.Address{s.Treasury}
	for a := range addrs {
		recipients = append(recipients, common.HexToAddress(a))
	}
	logs, err := s.Chain.TransferLogs(ctx, from, to, recipients)
	if err != nil {
		return false, err
	}
	after, err := s.Chain.BlockHeader(ctx, to)
	if err != nil {
		return false, err
	}
	now := s.Clock.Now()
	return false, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		for _, l := range logs {
			if err := s.store(ctx, tx, q, l, addrs, now); err != nil {
				return err
			}
		}
		if after.Hash() != before.Hash() {
			return nil
		}
		return q.SetCursor(ctx, db.SetCursorParams{ChainID: chainID, LastBlock: int64(to), LastHash: after.Hash().Hex(), Now: now}) //nolint:gosec // G115: a block height fits int64
	})
}

func stepBack(block uint64, confirmations int) uint64 {
	if block+1 < uint64(confirmations) { //nolint:gosec // G115: confirmations is at least 1 (config)
		return 0
	}
	return block + 1 - uint64(confirmations) //nolint:gosec // G115: as above
}

// store inserts one log as detected. A log already stored is moved back to detected in its new block only while it is
// not yet confirmed (a transaction mined again after a reorg keeps its tx hash and log index). deposit.detected is
// written only for a new customer deposit.
func (s *Scanner) store(ctx context.Context, tx pgx.Tx, q *db.Queries, l types.Log, addrs map[string]db.DepositAddress, now time.Time) error {
	from, to, base, err := usdc.UnpackTransferLog(l)
	if err != nil || l.Removed {
		slog.Warn("treasury: skipped a token log", "tx_hash", l.TxHash.Hex(), "log_index", l.Index, "err", err)
		return nil
	}
	toAddr, toIsDeposit := addrs[to.Hex()]
	_, fromIsDeposit := addrs[from.Hex()]
	kind, ok := Classify(to, from, s.Treasury, toIsDeposit, fromIsDeposit, s.CapitalSources, s.RampProvider)
	if !ok {
		return nil
	}
	cents, dust := usdc.SplitBase(base)
	if kind == KindSweep {
		cents, dust = 0, 0
	}
	txHash, logIndex, block := l.TxHash.Hex(), int32(l.Index), int64(l.BlockNumber) //nolint:gosec // G115: a log index and a height fit
	inserted, err := q.InsertDeposit(ctx, db.InsertDepositParams{
		TxHash: txHash, LogIndex: logIndex, Address: to.Hex(), Sender: from.Hex(), Kind: kind, AmountBase: base,
		CreditedMinor: cents, DustBase: dust, BlockNumber: block, BlockHash: l.BlockHash.Hex(), Now: now,
	})
	if err != nil {
		return err
	}
	if inserted == 0 {
		return q.RedetectDeposit(ctx, db.RedetectDepositParams{BlockNumber: block, BlockHash: l.BlockHash.Hex(), Now: now, TxHash: txHash, LogIndex: logIndex})
	}
	if kind != KindDeposit {
		return nil
	}
	return publish(ctx, tx, sweep.Ref(txHash, logIndex), "deposit.detected", now, &eventsv1.DepositDetected{
		AccountId: toAddr.AccountID, Address: to.Hex(), TxHash: txHash, LogIndex: logIndex, AmountBase: base, BlockNumber: l.BlockNumber,
	})
}

// confirm checks every detected row against the canonical chain: a block hash that changed means the log is orphaned;
// the same hash at the confirmation count makes it final, with its block time stored. The sweep and ramp legs are only
// recorded (never dust), a deposit under one cent ends as dust, and the rest wait to be posted. deposit.confirmed goes out in the same
// transaction, for customer deposits only.
func (s *Scanner) confirm(ctx context.Context, head uint64, addrs map[string]db.DepositAddress) error {
	q := db.New(s.Pool)
	rows, err := q.ListDetected(ctx)
	if err != nil {
		return err
	}
	headers := map[int64]*types.Header{}
	for _, r := range rows {
		block := uint64(r.BlockNumber) //nolint:gosec // G115: checked non-negative by the schema
		if block > head {
			continue
		}
		h, ok := headers[r.BlockNumber]
		if !ok {
			if h, err = s.Chain.BlockHeader(ctx, block); err != nil {
				return err
			}
			headers[r.BlockNumber] = h
		}
		now := s.Clock.Now()
		if h.Hash().Hex() != r.BlockHash {
			if err := q.OrphanDeposit(ctx, db.OrphanDepositParams{Now: now, TxHash: r.TxHash, LogIndex: r.LogIndex, BlockHash: r.BlockHash}); err != nil {
				return err
			}
			continue
		}
		if head-block+1 < uint64(s.Confirmations) { //nolint:gosec // G115: confirmations is at least 1 (config)
			continue
		}
		next := "confirmed"
		if r.Kind != KindSweep && r.Kind != KindRamp && r.CreditedMinor == 0 {
			next = "dust"
		}
		blockTime := time.Unix(int64(h.Time), 0).UTC() //nolint:gosec // G115: a block timestamp fits int64
		err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			d, err := db.New(tx).ConfirmDeposit(ctx, db.ConfirmDepositParams{
				Status: next, BlockTime: &blockTime, Now: now, TxHash: r.TxHash, LogIndex: r.LogIndex, BlockHash: r.BlockHash,
			})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && d.Kind != KindDeposit) {
				return nil
			}
			if err != nil {
				return err
			}
			a := addrs[d.Address]
			return publish(ctx, tx, sweep.Ref(d.TxHash, d.LogIndex), "deposit.confirmed", now, &eventsv1.DepositConfirmed{
				AccountId: a.AccountID, LedgerAccountCode: a.LedgerAccountCode, TxHash: d.TxHash, LogIndex: d.LogIndex,
				AmountBase: d.AmountBase, CreditedMinor: d.CreditedMinor, DustBase: d.DustBase, BlockNumber: block,
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// post credits every confirmed row through the ledger, keyed by its kind's prefix and the log, then marks it credited.
// A crash between the two posts again on the next tick and the ledger replays the key. A row the ledger refuses (say,
// a customer with no ledger account yet) is logged and retried next tick; the other rows go on.
func (s *Scanner) post(ctx context.Context, addrs map[string]db.DepositAddress) error {
	q := db.New(s.Pool)
	rows, err := q.ListToPost(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		ref := sweep.Ref(r.TxHash, r.LogIndex)
		req, err := postingOf(r, addrs)
		if err != nil {
			slog.Warn("treasury: deposit not postable", "ref", ref, "err", err)
			continue
		}
		if _, err := s.Ledger.PostTransaction(ctx, req); err != nil {
			slog.Warn("treasury: post deposit", "ref", ref, "key", req.GetIdempotencyKey(), "err", err)
			continue
		}
		if err := q.MarkCredited(ctx, db.MarkCreditedParams{Now: s.Clock.Now(), TxHash: r.TxHash, LogIndex: r.LogIndex}); err != nil {
			return err
		}
	}
	return nil
}

func postingOf(r db.Deposit, addrs map[string]db.DepositAddress) (*ledgerv1.PostTransactionRequest, error) {
	p := posting[r.Kind]
	credit := p.credit
	if r.Kind == KindDeposit {
		a, ok := addrs[r.Address]
		if !ok {
			return nil, fmt.Errorf("no deposit address row for %s", r.Address)
		}
		credit = a.LedgerAccountCode
	}
	if r.BlockTime == nil {
		return nil, errors.New("confirmed without a block time")
	}
	reference, err := structpb.NewStruct(map[string]any{"tx_hash": r.TxHash, "log_index": r.LogIndex})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.PostTransactionRequest{
		IdempotencyKey: p.prefix + sweep.Ref(r.TxHash, r.LogIndex), Type: p.typ, BusinessDate: r.BlockTime.UTC().Format("2006-01-02"),
		Reference: reference,
		Entries: []*ledgerv1.Entry{
			{AccountCode: p.debit, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: r.CreditedMinor},
			{AccountCode: credit, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: r.CreditedMinor},
		},
	}, nil
}

// startSweeps starts the sweep of every credited customer deposit. A sweep already started counts as started.
func (s *Scanner) startSweeps(ctx context.Context) error {
	rows, err := db.New(s.Pool).ListToSweep(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		ref := sweep.Ref(r.TxHash, r.LogIndex)
		if err := sweep.Start(ctx, s.Sweeps, s.TaskQueue, ref); err != nil {
			slog.Warn("treasury: start sweep", "ref", ref, "err", err)
		}
	}
	return nil
}

func publish(ctx context.Context, tx pgx.Tx, ref, eventType string, at time.Time, payload proto.Message) error {
	ev, err := outbox.Enveloped("deposit", ref, eventType, at, otel.Traceparent(ctx), payload)
	if err != nil {
		return err
	}
	return outbox.Insert(ctx, tx, ev)
}
