package accountstest

import (
	"context"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// maxLedgerKey is the longest idempotency key the ledger accepts (its maxTextBytes).
const maxLedgerKey = 256

// FakeLedger is an in-memory ledger behind a real gRPC listener. It stands in for the ledger service, which
// accounts-api may not import: it keeps accounts by code, balances, transactions and holds, with the paging and
// filters of ADR 0041, and counts the accounts it created.
type FakeLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	mu       sync.Mutex
	accounts map[string]*ledgerv1.Account
	posted   map[string]int64 // by account ID
	// system is the debits minus credits of each system account (any code without the customer: prefix) by code.
	system map[string]int64
	txs    []*ledgerv1.Transaction
	holds  []*ledgerv1.Hold
	byKey  map[string]*ledgerv1.Transaction // posted transactions by idempotency key
	// failAfterCreate makes the next CreateAccount create the account and then answer Unavailable.
	failAfterCreate bool
	// blockCreate makes CreateAccount wait for the caller's deadline before doing anything.
	blockCreate bool
	// gate holds the next CreateAccount until the test releases it; one call only.
	gate *createGate
	// holdsGate holds the next ListHolds call until the test releases it; one call only.
	holdsGate *createGate
	// failNextPost is the code the next PostTransaction answers with, once, before posting anything.
	failNextPost codes.Code
	// failReads, when set, is the code GetBalance, SummarizeCustomer, ListHolds and ListTransactions answer with.
	failReads codes.Code
}

// StartFakeLedger serves a FakeLedger and returns it with a client connected to it.
func StartFakeLedger(t *testing.T) (*FakeLedger, ledgerv1.LedgerServiceClient) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &FakeLedger{accounts: map[string]*ledgerv1.Account{}, posted: map[string]int64{}, system: map[string]int64{}, byKey: map[string]*ledgerv1.Transaction{}}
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

// GateListHolds holds the next ListHolds call. entered closes when that call is inside the ledger; release lets it go.
// Later calls are not held.
func (f *FakeLedger) GateListHolds() (entered <-chan struct{}, release func()) {
	g := &createGate{entered: make(chan struct{}), release: make(chan codes.Code, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdsGate = g
	return g.entered, func() { g.release <- codes.OK }
}

// FailNextPost makes the next PostTransaction answer with code and post nothing.
func (f *FakeLedger) FailNextPost(code codes.Code) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNextPost = code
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
	return f.FundOn(t, code, minor, "2026-12-05")
}

// FundOn is Fund with the business date (YYYY-MM-DD) the transaction carries.
func (f *FakeLedger) FundOn(t *testing.T, code string, minor int64, businessDate string) *ledgerv1.Transaction {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[code]
	if !ok {
		t.Fatalf("fund: no ledger account %s", code)
	}
	f.posted[acct.Id] += minor
	tx := &ledgerv1.Transaction{
		Id: newID(), Type: "deposit_usdc", BusinessDate: businessDate, CreatedAt: timestamppb.Now(),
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

// EndHolds ends every active hold on the account with this code, as a capture or a reversal would.
func (f *FakeLedger) EndHolds(t *testing.T, code string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[code]
	if !ok {
		t.Fatalf("end holds: no ledger account %s", code)
	}
	for _, h := range f.holds {
		if h.AccountId == acct.Id && h.Status == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
			h.Status, h.HeldMinor = ledgerv1.HoldStatus_HOLD_STATUS_REVERSED, 0
		}
	}
}

// PostedBalance is the posted balance of the account with this code.
func (f *FakeLedger) PostedBalance(t *testing.T, code string) int64 {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	acct, ok := f.accounts[code]
	if !ok {
		t.Fatalf("posted balance: no ledger account %s", code)
	}
	return f.posted[acct.Id]
}

// PostCount is how many transactions of this type the ledger holds.
func (f *FakeLedger) PostCount(typ string) int { return len(f.Posted(typ)) }

// Posted is the transactions of this type, oldest first.
func (f *FakeLedger) Posted(typ string) []*ledgerv1.Transaction {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*ledgerv1.Transaction
	for _, tx := range f.txs {
		if tx.Type == typ {
			out = append(out, tx)
		}
	}
	return out
}

// PostedByKey is the transaction posted under this idempotency key, or nil.
func (f *FakeLedger) PostedByKey(key string) *ledgerv1.Transaction {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byKey[key]
}

// SystemBalance is a system account's debits minus its credits, such as bank_cash's cash at the bank.
func (f *FakeLedger) SystemBalance(code string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.system[code]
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

// SummarizeCustomer sums the main account with this code and its <code>:agent: sub-accounts, as the ledger does.
func (f *FakeLedger) SummarizeCustomer(_ context.Context, req *ledgerv1.SummarizeCustomerRequest) (*ledgerv1.SummarizeCustomerResponse, error) {
	if err := f.readFailure(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	main, ok := f.accounts[req.GetAccountCode()]
	if !ok {
		return nil, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	resp := &ledgerv1.SummarizeCustomerResponse{Currency: main.Currency}
	for code, a := range f.accounts {
		isSub := strings.HasPrefix(code, main.Code+":agent:")
		if code != main.Code && !isSub {
			continue
		}
		posted, held := f.posted[a.Id], f.posted[a.Id]-f.available(a.Id)
		resp.TotalPostedMinor += posted
		resp.TotalHeldMinor += held
		if isSub {
			resp.SubaccountCount++
		} else {
			resp.Main = &ledgerv1.Balance{AccountId: a.Id, AccountCode: code, Currency: a.Currency, PostedMinor: posted, HeldMinor: held, AvailableMinor: posted - held}
		}
	}
	return resp, nil
}

// ListTransactions filters by account and business-date range (both ends included) and pages by ID, as the ledger does.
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
		inRange := (req.GetFrom() == "" || tx.BusinessDate >= req.GetFrom()) && (req.GetTo() == "" || tx.BusinessDate <= req.GetTo())
		if inRange && (req.GetAccountId() == "" || slices.ContainsFunc(tx.Entries, func(e *ledgerv1.Entry) bool { return e.AccountCode == code })) {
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
	gate := f.holdsGate
	f.holdsGate = nil
	f.mu.Unlock()
	if gate != nil {
		close(gate.entered)
		<-gate.release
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

// PostTransaction applies a posting once per idempotency key and refuses a debit of a customer account beyond its
// available funds with FailedPrecondition and a LedgerError of INSUFFICIENT_FUNDS, as the ledger does for the sub-account
// postings, and a key over 256 bytes with InvalidArgument. Like the ledger, clearing and ach_return may overdraw. A
// code without the customer: prefix is a system account, which always exists and is never funds-checked. It checks
// nothing else about the entries.
func (f *FakeLedger) PostTransaction(_ context.Context, req *ledgerv1.PostTransactionRequest) (*ledgerv1.PostTransactionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if code := f.failNextPost; code != codes.OK {
		f.failNextPost = codes.OK
		return nil, status.Error(code, "fake ledger: post failed")
	}
	if len(req.GetIdempotencyKey()) > maxLedgerKey {
		return nil, status.Error(codes.InvalidArgument, "fake ledger: idempotency key too long")
	}
	if tx, ok := f.byKey[req.GetIdempotencyKey()]; ok {
		return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
	}
	mayOverdraw := req.GetType() == "clearing" || req.GetType() == "ach_return"
	for _, e := range req.GetEntries() {
		if isSystem(e.GetAccountCode()) {
			continue
		}
		acct, ok := f.accounts[e.GetAccountCode()]
		if !ok {
			return nil, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
		}
		if !mayOverdraw && e.GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT && f.available(acct.Id) < e.GetAmountMinor() {
			return nil, refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS, "insufficient funds")
		}
	}
	for _, e := range req.GetEntries() {
		minor := e.GetAmountMinor()
		if e.GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT {
			minor = -minor
		}
		if isSystem(e.GetAccountCode()) {
			f.system[e.GetAccountCode()] -= minor
			continue
		}
		f.posted[f.accounts[e.GetAccountCode()].Id] += minor
	}
	tx := &ledgerv1.Transaction{
		Id: newID(), Type: req.GetType(), BusinessDate: req.GetBusinessDate(), Entries: req.GetEntries(), Reference: req.GetReference(), CreatedAt: timestamppb.Now(),
	}
	f.txs = append(f.txs, tx)
	f.byKey[req.GetIdempotencyKey()] = tx
	return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
}

func isSystem(code string) bool { return !strings.HasPrefix(code, "customer:") }

// available is posted minus the account's active holds. The caller holds f.mu.
func (f *FakeLedger) available(accountID string) int64 {
	avail := f.posted[accountID]
	for _, h := range f.holds {
		if h.AccountId == accountID && h.Status == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
			avail -= h.HeldMinor
		}
	}
	return avail
}

func refusal(code codes.Code, reason commonv1.Reason, msg string) error {
	st, err := status.New(code, msg).WithDetails(&ledgerv1.LedgerError{Reason: reason})
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return st.Err()
}
