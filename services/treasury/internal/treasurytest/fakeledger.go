package treasurytest

import (
	"context"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// FakeLedger records PostTransaction calls the way the ledger answers them: a repeated idempotency key returns the
// first transaction and posts nothing, an entry of zero or less or an unbalanced posting is InvalidArgument, and a
// "customer:" account is NotFound (REASON_ACCOUNT_NOT_FOUND) until AddAccount. Other codes are system accounts and always
// exist. Every other method panics on the nil embedded client.
type FakeLedger struct {
	ledgerv1.LedgerServiceClient

	mu       sync.Mutex
	accounts map[string]bool
	posts    []*ledgerv1.PostTransactionRequest
	byKey    map[string]*ledgerv1.Transaction
	calls    map[string]int
}

// NewFakeLedger has no customer accounts.
func NewFakeLedger() *FakeLedger {
	return &FakeLedger{accounts: map[string]bool{}, byKey: map[string]*ledgerv1.Transaction{}, calls: map[string]int{}}
}

// AddAccount opens a customer account, by code.
func (f *FakeLedger) AddAccount(code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[code] = true
}

// PostTransaction implements ledgerv1.LedgerServiceClient.
func (f *FakeLedger) PostTransaction(_ context.Context, in *ledgerv1.PostTransactionRequest, _ ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[in.GetIdempotencyKey()]++
	if tx, ok := f.byKey[in.GetIdempotencyKey()]; ok {
		return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
	}
	var balance int64
	for _, e := range in.GetEntries() {
		if e.GetAmountMinor() <= 0 {
			return nil, status.Error(codes.InvalidArgument, "every entry amount must be positive")
		}
		if strings.HasPrefix(e.GetAccountCode(), "customer:") && !f.accounts[e.GetAccountCode()] {
			st, err := status.New(codes.NotFound, "account "+e.GetAccountCode()+" not found").
				WithDetails(&ledgerv1.LedgerError{Reason: commonv1.Reason_REASON_ACCOUNT_NOT_FOUND})
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
			return nil, st.Err()
		}
		if e.GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT {
			balance += e.GetAmountMinor()
		} else {
			balance -= e.GetAmountMinor()
		}
	}
	if balance != 0 || len(in.GetEntries()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "the posting does not balance")
	}
	tx := &ledgerv1.Transaction{Id: in.GetIdempotencyKey(), IdempotencyKey: in.GetIdempotencyKey(), Type: in.GetType(),
		BusinessDate: in.GetBusinessDate(), Entries: in.GetEntries(), Reference: in.GetReference()}
	f.byKey[in.GetIdempotencyKey()] = tx
	f.posts = append(f.posts, proto.Clone(in).(*ledgerv1.PostTransactionRequest))
	return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
}

// Posts are the postings made, the first per idempotency key, in order.
func (f *FakeLedger) Posts() []*ledgerv1.PostTransactionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.PostTransactionRequest(nil), f.posts...)
}

// Net is the account's debits minus its credits: an asset such as treasury_usdc grows positive, a credited customer
// goes negative.
func (f *FakeLedger) Net(code string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var net int64
	for _, p := range f.posts {
		for _, e := range p.GetEntries() {
			if e.GetAccountCode() != code {
				continue
			}
			if e.GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT {
				net += e.GetAmountMinor()
			} else {
				net -= e.GetAmountMinor()
			}
		}
	}
	return net
}

// Calls is how many times key was posted, repeats and refusals included.
func (f *FakeLedger) Calls(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[key]
}
