package accountstest

import (
	"context"
	"net"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// FakeLedger is an in-memory ledger behind a real gRPC listener. It stands in for the ledger service, which
// accounts-api may not import: it keeps accounts by code, balances, transactions and holds, with the paging and
// filters of ADR 0041, and counts the accounts it created.
type FakeLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	mu       sync.Mutex
	accounts map[string]*ledgerv1.Account
	posted   map[string]int64 // by account ID
	txs      []*ledgerv1.Transaction
	holds    []*ledgerv1.Hold
	// failAfterCreate makes the next CreateAccount create the account and then answer Unavailable.
	failAfterCreate bool
	// blockCreate makes CreateAccount wait for the caller's deadline before doing anything.
	blockCreate bool
	// gate holds the next CreateAccount until the test releases it; one call only.
	gate *createGate
	// failReads, when set, is the code GetBalance, ListHolds and ListTransactions answer with.
	failReads codes.Code
}

// StartFakeLedger serves a FakeLedger and returns it with a client connected to it.
func StartFakeLedger(t *testing.T) (*FakeLedger, ledgerv1.LedgerServiceClient) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &FakeLedger{accounts: map[string]*ledgerv1.Account{}, posted: map[string]int64{}}
	srv := grpc.NewServer()
	ledgerv1.RegisterLedgerServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); srv.Stop() })
	return f, ledgerv1.NewLedgerServiceClient(conn)
}

// FailNextCreateAfterCreating makes the next CreateAccount succeed in the ledger but fail for the caller.
func (f *FakeLedger) FailNextCreateAfterCreating() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAfterCreate = true
}

// BlockCreateAccount makes CreateAccount hang until the caller gives up, without creating anything.
func (f *FakeLedger) BlockCreateAccount() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockCreate = true
}

type createGate struct {
	entered chan struct{}
	release chan codes.Code
}

// GateCreateAccount holds the next CreateAccount call. entered closes when that call is inside the ledger; release
// lets it go and answers with code (codes.OK to create the account). Later calls are not held.
func (f *FakeLedger) GateCreateAccount() (entered <-chan struct{}, release func(codes.Code)) {
	g := &createGate{entered: make(chan struct{}), release: make(chan codes.Code, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = g
	return g.entered, func(c codes.Code) { g.release <- c }
}

// FailReads makes the read RPCs answer with code.
func (f *FakeLedger) FailReads(code codes.Code) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failReads = code
}

func (f *FakeLedger) readFailure() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failReads == codes.OK {
		return nil
	}
	return status.Error(f.failReads, "fake ledger: read failed")
}

// AccountCount is how many ledger accounts exist.
func (f *FakeLedger) AccountCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.accounts)
}

// Fund posts a deposit of minor to the account with this code and returns the transaction.
func (f *FakeLedger) Fund(t *testing.T, code string, minor int64) *ledgerv1.Transaction {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[code]
	if !ok {
		t.Fatalf("fund: no ledger account %s", code)
	}
	f.posted[acct.Id] += minor
	tx := &ledgerv1.Transaction{
		Id: newID(), Type: "deposit_usdc", BusinessDate: "2026-12-05", CreatedAt: timestamppb.Now(),
		Entries: []*ledgerv1.Entry{
			{AccountCode: "deposit_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: minor},
			{AccountCode: code, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: minor},
		},
	}
	f.txs = append(f.txs, tx)
	return tx
}

// Hold places an active hold of minor on the account with this code.
func (f *FakeLedger) Hold(t *testing.T, code, lifecycle string, minor int64) *ledgerv1.Hold {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[code]
	if !ok {
		t.Fatalf("hold: no ledger account %s", code)
	}
	h := &ledgerv1.Hold{
		Id: newID(), AccountId: acct.Id, LifecycleId: lifecycle, AuthorizedMinor: minor, HeldMinor: minor,
		Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, ExpiresAt: timestamppb.Now(), CreatedAt: timestamppb.Now(), UpdatedAt: timestamppb.Now(),
	}
	f.holds = append(f.holds, h)
	return h
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// CreateAccount creates the account once per code.
func (f *FakeLedger) CreateAccount(ctx context.Context, req *ledgerv1.CreateAccountRequest) (*ledgerv1.CreateAccountResponse, error) {
	f.mu.Lock()
	block, gate := f.blockCreate, f.gate
	f.gate = nil
	f.mu.Unlock()
	if gate != nil {
		close(gate.entered)
		if code := <-gate.release; code != codes.OK {
			return nil, status.Error(code, "fake ledger: gated call failed")
		}
	}
	if block {
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(10 * time.Second): // a safety net so a missing client deadline fails a test instead of hanging it
			return nil, status.Error(codes.Internal, "fake ledger: nobody gave up")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[req.GetCode()]
	if !ok {
		acct = &ledgerv1.Account{Id: newID(), Code: req.GetCode(), Kind: "liability", Currency: "USD"}
		f.accounts[acct.Code] = acct
	}
	if f.failAfterCreate {
		f.failAfterCreate = false
		return nil, status.Error(codes.Unavailable, "fake ledger: dropped the reply")
	}
	return &ledgerv1.CreateAccountResponse{Account: acct}, nil
}

// GetBalance answers by account ID, with held the sum of the account's active holds.
func (f *FakeLedger) GetBalance(_ context.Context, req *ledgerv1.GetBalanceRequest) (*ledgerv1.GetBalanceResponse, error) {
	if err := f.readFailure(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.accounts {
		if a.Id != req.GetAccountId() {
			continue
		}
		var held int64
		for _, h := range f.holds {
			if h.AccountId == a.Id && h.Status == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
				held += h.HeldMinor
			}
		}
		posted := f.posted[a.Id]
		return &ledgerv1.GetBalanceResponse{Balance: &ledgerv1.Balance{
			AccountId: a.Id, AccountCode: a.Code, Currency: a.Currency, PostedMinor: posted, HeldMinor: held, AvailableMinor: posted - held,
		}}, nil
	}
	return nil, status.Error(codes.NotFound, "no such account")
}

// ListTransactions filters by account and pages by ID, as the ledger does.
func (f *FakeLedger) ListTransactions(_ context.Context, req *ledgerv1.ListTransactionsRequest) (*ledgerv1.ListTransactionsResponse, error) {
	if err := f.readFailure(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var code string
	for _, a := range f.accounts {
		if a.Id == req.GetAccountId() {
			code = a.Code
		}
	}
	var ids []string
	byID := map[string]*ledgerv1.Transaction{}
	for _, tx := range f.txs {
		if req.GetAccountId() == "" || slices.ContainsFunc(tx.Entries, func(e *ledgerv1.Entry) bool { return e.AccountCode == code }) {
			ids = append(ids, tx.Id)
			byID[tx.Id] = tx
		}
	}
	page, next := pageIDs(ids, req.GetPageToken(), req.GetNewestFirst(), int(req.GetLimit()))
	resp := &ledgerv1.ListTransactionsResponse{NextPageToken: next}
	for _, id := range page {
		resp.Transactions = append(resp.Transactions, byID[id])
	}
	return resp, nil
}

// ListHolds filters by account and status and pages by ID.
func (f *FakeLedger) ListHolds(_ context.Context, req *ledgerv1.ListHoldsRequest) (*ledgerv1.ListHoldsResponse, error) {
	if err := f.readFailure(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	byID := map[string]*ledgerv1.Hold{}
	for _, h := range f.holds {
		if (req.GetAccountId() == "" || h.AccountId == req.GetAccountId()) &&
			(req.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED || h.Status == req.GetStatus()) {
			ids = append(ids, h.Id)
			byID[h.Id] = h
		}
	}
	page, next := pageIDs(ids, req.GetPageToken(), req.GetNewestFirst(), int(req.GetLimit()))
	resp := &ledgerv1.ListHoldsResponse{NextPageToken: next}
	for _, id := range page {
		resp.Holds = append(resp.Holds, byID[id])
	}
	return resp, nil
}

// pageIDs keyset-pages sorted IDs: after the token going up, before it going down.
func pageIDs(ids []string, token string, newestFirst bool, limit int) (page []string, next string) {
	sort.Strings(ids)
	if newestFirst {
		slices.Reverse(ids)
	}
	if token != "" {
		i := sort.Search(len(ids), func(i int) bool {
			if newestFirst {
				return ids[i] < token
			}
			return ids[i] > token
		})
		ids = ids[i:]
	}
	if limit == 0 {
		limit = 50
	}
	if len(ids) > limit {
		return ids[:limit], ids[limit-1]
	}
	return ids, ""
}
