// Package recontest is recon's test harness: Postgres over platform/pgtest (one container per test binary, a migrated
// recon database per test), fake ledger, pour and treasury clients, and a fake network-sim serving settlement
// advice. Import it only from integration tests: it starts containers.
package recontest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/recon/db/migrations"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
)

var cfg = pgtest.Config{AppRole: "recon_app", Migrations: migrations.FS}

// Main starts Postgres, creates the recon_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(recontest.Main(m)) }, in a file tagged integration.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as recon_app.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}

// NetworkPayableID is the ledger account ID FakeLedger gives network_payable.
const NetworkPayableID = "00000000-0000-7000-8000-000000000005"

// FakeLedger answers GetBalance by account code with the posted balance set for it, and ListTransactions on
// network_payable with the transactions added, two per page. Any other method panics.
type FakeLedger struct {
	ledgerv1.LedgerServiceClient

	mu       sync.Mutex
	balances map[string]int64
	txs      []*ledgerv1.Transaction
}

// NewFakeLedger returns a FakeLedger whose accounts all hold 0.
func NewFakeLedger() *FakeLedger { return &FakeLedger{balances: map[string]int64{}} }

// SetBalance sets the posted balance of the account code.
func (f *FakeLedger) SetBalance(code string, minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances[code] = minor
}

// AddNetworkPayable adds a transaction with an entry on network_payable.
func (f *FakeLedger) AddNetworkPayable(tx *ledgerv1.Transaction) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txs = append(f.txs, tx)
}

// GetBalance answers by account code only.
func (f *FakeLedger) GetBalance(_ context.Context, in *ledgerv1.GetBalanceRequest, _ ...grpc.CallOption) (*ledgerv1.GetBalanceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ""
	if in.GetAccountCode() == "network_payable" {
		id = NetworkPayableID
	}
	return &ledgerv1.GetBalanceResponse{Balance: &ledgerv1.Balance{
		AccountId: id, AccountCode: in.GetAccountCode(), Currency: "USD", PostedMinor: f.balances[in.GetAccountCode()],
	}}, nil
}

// ListTransactions pages the added transactions two at a time, so a caller that stops after one page misses some.
func (f *FakeLedger) ListTransactions(_ context.Context, in *ledgerv1.ListTransactionsRequest, _ ...grpc.CallOption) (*ledgerv1.ListTransactionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.GetAccountId() != NetworkPayableID {
		return &ledgerv1.ListTransactionsResponse{}, nil
	}
	start := 0
	if in.GetPageToken() != "" {
		for i, tx := range f.txs {
			if tx.GetId() == in.GetPageToken() {
				start = i + 1
			}
		}
	}
	end := min(start+2, len(f.txs))
	resp := &ledgerv1.ListTransactionsResponse{}
	for _, tx := range f.txs[start:end] {
		resp.Transactions = append(resp.Transactions, proto.Clone(tx).(*ledgerv1.Transaction))
	}
	if end < len(f.txs) {
		resp.NextPageToken = f.txs[end-1].GetId()
	}
	return resp, nil
}

// FakePour answers GetBatch and ListClearingRecords with what was set for the date. Any other method panics.
type FakePour struct {
	pourv1.PourServiceClient

	mu      sync.Mutex
	batches map[string]*pourv1.Batch
	records map[string][]*pourv1.ClearingRecord
}

// NewFakePour returns a FakePour that knows no date.
func NewFakePour() *FakePour {
	return &FakePour{batches: map[string]*pourv1.Batch{}, records: map[string][]*pourv1.ClearingRecord{}}
}

// Set makes the batch and its records the date's.
func (f *FakePour) Set(b *pourv1.Batch, records ...*pourv1.ClearingRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches[b.GetBusinessDate()] = b
	f.records[b.GetBusinessDate()] = records
}

// GetBatch answers a set date, and any other with NotFound, as pour does.
func (f *FakePour) GetBatch(_ context.Context, in *pourv1.GetBatchRequest, _ ...grpc.CallOption) (*pourv1.GetBatchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.batches[in.GetBusinessDate()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	return &pourv1.GetBatchResponse{Batch: proto.Clone(b).(*pourv1.Batch)}, nil
}

// ListClearingRecords answers the date's records, none for an unknown date.
func (f *FakePour) ListClearingRecords(_ context.Context, in *pourv1.ListClearingRecordsRequest, _ ...grpc.CallOption) (*pourv1.ListClearingRecordsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &pourv1.ListClearingRecordsResponse{}
	for _, r := range f.records[in.GetBusinessDate()] {
		resp.Records = append(resp.Records, proto.Clone(r).(*pourv1.ClearingRecord))
	}
	return resp, nil
}

// FakeTreasury answers GetOnChainBalances with the balances set and GetTransfer with the transfers set. Any other
// method panics.
type FakeTreasury struct {
	treasuryv1.TreasuryServiceClient

	mu        sync.Mutex
	balances  *treasuryv1.GetOnChainBalancesResponse
	transfers map[string]*treasuryv1.Transfer
	reads     int
}

// NewFakeTreasury returns a FakeTreasury at block 1 with nothing on chain.
func NewFakeTreasury() *FakeTreasury {
	return &FakeTreasury{balances: &treasuryv1.GetOnChainBalancesResponse{BlockNumber: 1}, transfers: map[string]*treasuryv1.Transfer{}}
}

// SetBalances sets what GetOnChainBalances returns.
func (f *FakeTreasury) SetBalances(b *treasuryv1.GetOnChainBalancesResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances = b
}

// SetTransfer stores a transfer under its intent key.
func (f *FakeTreasury) SetTransfer(t *treasuryv1.Transfer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transfers[t.GetIntentKey()] = t
}

// Reads is how many GetOnChainBalances calls were made.
func (f *FakeTreasury) Reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// GetOnChainBalances answers the balances set, for block 0 only (the newest with 10 confirmations).
func (f *FakeTreasury) GetOnChainBalances(_ context.Context, in *treasuryv1.GetOnChainBalancesRequest, _ ...grpc.CallOption) (*treasuryv1.GetOnChainBalancesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if in.GetBlockNumber() != 0 {
		return nil, status.Error(codes.InvalidArgument, "the fake serves the newest confirmed block only")
	}
	return proto.Clone(f.balances).(*treasuryv1.GetOnChainBalancesResponse), nil
}

// GetTransfer answers a stored transfer, and any other key with NotFound, as treasury does.
func (f *FakeTreasury) GetTransfer(_ context.Context, in *treasuryv1.GetTransferRequest, _ ...grpc.CallOption) (*treasuryv1.GetTransferResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.transfers[in.GetIntentKey()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no transfer for this intent key")
	}
	return &treasuryv1.GetTransferResponse{Transfer: proto.Clone(t).(*treasuryv1.Transfer)}, nil
}

// NetworkSim is a fake network-sim serving GET /v1/settlement-advice/{date}: the advice set for the date, or 404.
type NetworkSim struct {
	URL string

	mu     sync.Mutex
	advice map[string]match.Advice
}

// StartNetworkSim starts the fake; it stops with the test.
func StartNetworkSim(t *testing.T) *NetworkSim {
	t.Helper()
	n := &NetworkSim{advice: map[string]match.Advice{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date, ok := strings.CutPrefix(r.URL.Path, "/v1/settlement-advice/")
		n.mu.Lock()
		a, found := n.advice[date]
		n.mu.Unlock()
		if !ok || !found || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"business_date": date, "net_minor": a.NetMinor, "currency": "USD", "asset": "USDC", "chain_id": 31337,
			"settlement_address": a.SettlementAddress,
		})
	}))
	t.Cleanup(srv.Close)
	n.URL = srv.URL
	return n
}

// SetAdvice sets the advice served for date.
func (n *NetworkSim) SetAdvice(date string, a match.Advice) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.advice[date] = a
}
