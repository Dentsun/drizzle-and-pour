//go:build integration

package watcher_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/watcher"
)

func TestMain(m *testing.M) { os.Exit(networksimtest.Main(m)) }

var (
	token  = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	wallet = common.HexToAddress("0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65")
	payer  = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	other  = common.HexToAddress("0x00000000000000000000000000000000000000b2")
)

// fakeChain serves the logs it holds the way eth_getLogs would: the token's address, the Transfer topic, the recipient
// and the block range of the query decide what comes back.
type fakeChain struct {
	mu   sync.Mutex
	head uint64
	logs []types.Log
}

func (c *fakeChain) BlockNumber(context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.head, nil
}

func (c *fakeChain) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []types.Log
	for _, l := range c.logs {
		if l.BlockNumber < q.FromBlock.Uint64() || l.BlockNumber > q.ToBlock.Uint64() ||
			!slices.Contains(q.Addresses, l.Address) || !slices.Contains(q.Topics[0], l.Topics[0]) ||
			(len(q.Topics[2]) > 0 && !slices.Contains(q.Topics[2], l.Topics[2])) {
			continue
		}
		out = append(out, l)
	}
	return out, nil
}

func (c *fakeChain) transfer(txByte byte, index uint, block uint64, to common.Address, base int64) types.Log {
	l := types.Log{
		Address:     token,
		Topics:      []common.Hash{usdc.TransferTopic(), common.BytesToHash(payer.Bytes()), common.BytesToHash(to.Bytes())},
		Data:        common.LeftPadBytes(big.NewInt(base).Bytes(), 32),
		BlockNumber: block,
		TxHash:      common.Hash{txByte},
		Index:       index,
	}
	c.mu.Lock()
	c.logs = append(c.logs, l)
	c.mu.Unlock()
	return l
}

func (c *fakeChain) setHead(h uint64) { c.mu.Lock(); c.head = h; c.mu.Unlock() }

type env struct {
	db    *networksimtest.DB
	chain *fakeChain
	w     *watcher.Watcher
	q     *db.Queries
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := networksimtest.New(t)
	pool := d.AppPool(4)
	chain := &fakeChain{}
	clk := clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC))
	return &env{db: d, chain: chain, w: watcher.New(pool, chain, token, wallet, clk), q: db.New(pool)}
}

// closeDay stores a closed day with the given net, as the cut would.
func (e *env) closeDay(t *testing.T, date string, net int64) {
	t.Helper()
	_, err := e.db.Owner.Exec(context.Background(), `insert into clearing_files
		(business_date, source, bytes, sha256, record_count, purchases_minor, refunds_minor, interchange_minor, net_minor, created_at)
		values ($1::date, $1::date::text, '\x00', repeat('0', 64), 0, $2::bigint, 0, 0, $2::bigint, now())`, date, net)
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) poll(t *testing.T) {
	t.Helper()
	if err := e.w.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *env) status(t *testing.T, date string) (net int64, txHash string) {
	t.Helper()
	d, _ := time.Parse(time.DateOnly, date)
	row, err := e.q.GetSettlementStatus(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	return row.NetMinor, row.TxHash
}

func (e *env) count(t *testing.T, where string) (n int) {
	t.Helper()
	if err := e.db.Owner.QueryRow(context.Background(), "select count(*) from settlements where "+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestWatcher_ExactAmount_MarksDaySettled(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	l := e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.setHead(14) // block 5 has 10 confirmations
	e.poll(t)
	if net, hash := e.status(t, "2026-12-05"); net != 450 || hash != l.TxHash.Hex() {
		t.Fatalf("status: net %d, tx %q, want 450 and %s", net, hash, l.TxHash.Hex())
	}
}

func TestWatcher_WrongAmount_NotSettled(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	e.chain.transfer(1, 0, 5, wallet, 4_500_001) // one base unit over: dust is not the net
	e.chain.transfer(2, 0, 5, wallet, 4_499_999)
	e.chain.transfer(3, 0, 5, other, 4_500_000) // a payment to someone else
	e.chain.setHead(14)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash != "" {
		t.Errorf("a wrong amount settled the day: tx %q", hash)
	}
	if got := e.count(t, "business_date is null"); got != 2 {
		t.Errorf("%d unmatched logs kept, want 2 (the transfer to another address is not the wallet's)", got)
	}
}

func TestWatcher_BeforeTenConfirmations_NotSettled(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.setHead(13) // 9 confirmations
	e.poll(t)
	if got := e.count(t, "true"); got != 0 {
		t.Fatalf("%d logs stored with 9 confirmations, want none", got)
	}
	e.chain.setHead(14)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash == "" {
		t.Error("the day is still unsettled with 10 confirmations")
	}
}

func TestWatcher_RescanSameLogs_NoChange(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	e.closeDay(t, "2026-12-06", 450)
	first := e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.transfer(2, 0, 6, wallet, 4_500_000)
	e.chain.setHead(20)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash != first.TxHash.Hex() {
		t.Fatalf("the oldest day must take the first log: %q", hash)
	}
	if _, hash := e.status(t, "2026-12-06"); hash == "" || hash == first.TxHash.Hex() {
		t.Fatalf("the second log must settle the next day: %q", hash)
	}

	if _, err := e.db.Owner.Exec(context.Background(), "update settlement_scan set next_block = 0"); err != nil {
		t.Fatal(err)
	}
	e.poll(t)
	e.poll(t)
	if got := e.count(t, "true"); got != 2 {
		t.Errorf("%d logs after a rescan, want 2", got)
	}
	if _, hash := e.status(t, "2026-12-05"); hash != first.TxHash.Hex() {
		t.Errorf("a rescan moved the first day to %q", hash)
	}
}

func TestWatcher_DayClosedAfterPayment_MatchedOnNextPoll(t *testing.T) {
	e := newEnv(t)
	e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.setHead(14)
	e.poll(t)
	e.closeDay(t, "2026-12-05", 450)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash == "" {
		t.Error("a payment that came before the cut never settled its day")
	}
}

func TestWatcher_OversizedAmount_SkippedNotHalting(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	huge := e.chain.transfer(1, 0, 5, wallet, 0)
	e.chain.mu.Lock()
	e.chain.logs[0].Data = common.LeftPadBytes(new(big.Int).Lsh(big.NewInt(1), 64).Bytes(), 32) // 2^64 does not fit int64
	e.chain.mu.Unlock()
	good := e.chain.transfer(2, 0, 6, wallet, 4_500_000)
	e.chain.setHead(15)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash != good.TxHash.Hex() {
		t.Fatalf("tx %q, want %s: the unreadable transfer %s stopped the watcher", hash, good.TxHash.Hex(), huge.TxHash.Hex())
	}
}

func TestWatcher_ZeroNetIsNeverMatched(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 0)
	e.chain.transfer(1, 0, 5, wallet, 0)
	e.chain.setHead(14)
	e.poll(t)
	if _, hash := e.status(t, "2026-12-05"); hash != "" {
		t.Errorf("a zero transfer settled an empty day: %q", hash)
	}
}

func TestWatcher_ConcurrentPolls_StoreOnce(t *testing.T) {
	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.setHead(14)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.w.Poll(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := e.count(t, "true"); got != 1 {
		t.Errorf("%d rows after concurrent polls, want 1", got)
	}
	if got := e.count(t, "business_date is not null"); got != 1 {
		t.Errorf("%d matched, want 1", got)
	}
}

// syncBuffer is a log sink the watcher goroutine writes while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.Write(p) }
func (b *syncBuffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

func TestWatcher_RunCallsEachThenStepAfterAPoll(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := newEnv(t)
	e.closeDay(t, "2026-12-05", 450)
	e.chain.transfer(1, 0, 5, wallet, 4_500_000)
	e.chain.setHead(14)
	var calls, settledFirst atomic.Int32
	date := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	step := func(ctx context.Context) error {
		if row, err := e.q.GetSettlementStatus(ctx, date); err == nil && row.TxHash != "" && calls.Load() == 0 {
			settledFirst.Store(1)
		}
		calls.Add(1)
		return nil
	}
	failing := func(context.Context) error {
		return &url.Error{Op: "Post", URL: "https://rpc.example/v2/secret-key", Err: errors.New("connection refused")}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx, 10*time.Millisecond, failing, step); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if calls.Load() < 3 {
		t.Fatalf("the step ran %d times, want the loop to go on past the failing step", calls.Load())
	}
	if settledFirst.Load() != 1 {
		t.Error("the first step ran before the poll marked the day settled")
	}
	if out := logs.String(); !strings.Contains(out, "connection refused") || strings.Contains(out, "secret-key") {
		t.Errorf("the failing step should be logged without its URL, got %q", out)
	}
}
