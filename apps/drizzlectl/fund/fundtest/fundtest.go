// Package fundtest is an in-memory stand-in for the ledger's PostTransaction, for tests of code that uses fund.
package fundtest

import (
	"context"
	"sync"

	"google.golang.org/grpc"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// Ledger follows the real ledger's rule: the first request for a key posts and stores its transaction, and any later
// request with that key gets the stored one back, whatever its body says. Err, when set, fails every call.
type Ledger struct {
	Err error

	mu       sync.Mutex
	byKey    map[string]*ledgerv1.Transaction
	requests []*ledgerv1.PostTransactionRequest
}

// PostTransaction records the request and posts or replays it.
func (l *Ledger) PostTransaction(_ context.Context, in *ledgerv1.PostTransactionRequest, _ ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, in)
	if l.Err != nil {
		return nil, l.Err
	}
	if l.byKey == nil {
		l.byKey = map[string]*ledgerv1.Transaction{}
	}
	key := in.GetIdempotencyKey()
	tx, ok := l.byKey[key]
	if !ok {
		tx = &ledgerv1.Transaction{Id: "tx-" + key, IdempotencyKey: key, Type: in.GetType(), Entries: in.GetEntries(), Reference: in.GetReference()}
		l.byKey[key] = tx
	}
	return &ledgerv1.PostTransactionResponse{Transaction: tx}, nil
}

// Requests returns every request received, repeats included.
func (l *Ledger) Requests() []*ledgerv1.PostTransactionRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*ledgerv1.PostTransactionRequest(nil), l.requests...)
}

// Postings returns the number of distinct keys posted.
func (l *Ledger) Postings() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byKey)
}
