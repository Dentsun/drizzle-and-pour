// Package recontest is recon's test harness: Postgres over platform/pgtest (one container per test binary, a migrated
// recon database per test), fake ledger, pour and treasury clients, a fake network-sim serving settlement advice and a
// fake bank-sim serving statements. Main and New start containers, so only integration tests call them; the fakes
// start none.
package recontest

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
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

// Account IDs FakeLedger gives the accounts recon lists transactions on.
const (
	NetworkPayableID = "00000000-0000-7000-8000-000000000005"
	BankCashID       = "00000000-0000-7000-8000-000000000006"
)

var accountIDs = map[string]string{"network_payable": NetworkPayableID, "bank_cash": BankCashID}

// FakeLedger answers TrialBalance with the posted balances set, and ListTransactions on network_payable and bank_cash
// with the transactions added to them, two per page. Any other method panics.
type FakeLedger struct {
	ledgerv1.LedgerServiceClient

	mu       sync.Mutex
	balances map[string]int64
	txs      map[string][]*ledgerv1.Transaction
}

// NewFakeLedger returns a FakeLedger whose accounts all hold 0. Like the ledger's seeded system accounts,
// network_payable and bank_cash are listed from the start.
func NewFakeLedger() *FakeLedger {
	return &FakeLedger{balances: map[string]int64{"network_payable": 0, "bank_cash": 0}, txs: map[string][]*ledgerv1.Transaction{}}
}

// SetBalance sets the posted balance of the account code; an account set to 0 is listed by TrialBalance too.
func (f *FakeLedger) SetBalance(code string, minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances[code] = minor
}

// AddNetworkPayable adds a transaction with an entry on network_payable.
func (f *FakeLedger) AddNetworkPayable(tx *ledgerv1.Transaction) { f.add(NetworkPayableID, tx) }

// AddBankCash adds a transaction with an entry on bank_cash. It does not change the balance SetBalance set.
func (f *FakeLedger) AddBankCash(tx *ledgerv1.Transaction) { f.add(BankCashID, tx) }

func (f *FakeLedger) add(accountID string, tx *ledgerv1.Transaction) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txs[accountID] = append(f.txs[accountID], tx)
}

// TrialBalance lists every account set, in code order, with the IDs of network_payable and bank_cash. The totals
// are not computed: recon reads the accounts only.
func (f *FakeLedger) TrialBalance(context.Context, *ledgerv1.TrialBalanceRequest, ...grpc.CallOption) (*ledgerv1.TrialBalanceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &ledgerv1.TrialBalanceResponse{Balanced: true}
	for _, code := range slices.Sorted(maps.Keys(f.balances)) {
		resp.Accounts = append(resp.Accounts, &ledgerv1.Balance{
			AccountId: accountIDs[code], AccountCode: code, Currency: "USD", PostedMinor: f.balances[code], AvailableMinor: f.balances[code],
		})
	}
	return resp, nil
}

// ListTransactions pages the transactions added to the account two at a time, so a caller that stops after one page
// misses some.
func (f *FakeLedger) ListTransactions(_ context.Context, in *ledgerv1.ListTransactionsRequest, _ ...grpc.CallOption) (*ledgerv1.ListTransactionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	txs := f.txs[in.GetAccountId()]
	start := 0
	if in.GetPageToken() != "" {
		for i, tx := range txs {
			if tx.GetId() == in.GetPageToken() {
				start = i + 1
			}
		}
	}
	end := min(start+2, len(txs))
	resp := &ledgerv1.ListTransactionsResponse{}
	for _, tx := range txs[start:end] {
		resp.Transactions = append(resp.Transactions, proto.Clone(tx).(*ledgerv1.Transaction))
	}
	if end < len(txs) {
		resp.NextPageToken = txs[end-1].GetId()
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

// BankSim is a fake bank-sim serving GET /v1/statements/{date}: the statement set, whatever the date, and it records
// the dates asked for.
type BankSim struct {
	URL string

	mu        sync.Mutex
	statement match.Statement
	dates     []string
	afterRead func()
}

// StartBankSim starts the fake with an empty statement (closing balance 0, no entries); it stops with the test.
func StartBankSim(t *testing.T) *BankSim {
	t.Helper()
	b := &BankSim{statement: match.Statement{Entries: []match.StatementEntry{}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date, ok := strings.CutPrefix(r.URL.Path, "/v1/statements/")
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		b.mu.Lock()
		b.dates = append(b.dates, date)
		st, after := b.statement, b.afterRead
		b.mu.Unlock()
		if after != nil {
			after()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"business_date": date, "closing_balance_minor": st.ClosingBalanceMinor, "entries": st.Entries})
	}))
	t.Cleanup(srv.Close)
	b.URL = srv.URL
	return b
}

// SetStatement sets the statement served.
func (b *BankSim) SetStatement(s match.Statement) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statement = s
}

// AfterRead sets fn to run on each request once the statement served is taken, as if the bank moved on mid-run.
func (b *BankSim) AfterRead(fn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.afterRead = fn
}

// Dates are the statement dates asked for, in order.
func (b *BankSim) Dates() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.dates)
}
