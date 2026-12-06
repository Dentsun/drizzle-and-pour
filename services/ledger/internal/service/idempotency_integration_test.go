//go:build integration

package service_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

// wire is the full serialised response, so "same result" means every field, not only the ID.
func wire(m proto.Message) (string, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	return string(b), err
}

func (e *env) postCapital(t *testing.T, key string) func() (string, error) {
	return func() (string, error) {
		resp, err := e.post(ctxT(t), key, "capital", nil, debit("treasury_usdc", 100), credit("equity_capital", 100))
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	}
}

func decode(t *testing.T, wired string) *ledgerv1.Transaction {
	t.Helper()
	tx := &ledgerv1.Transaction{}
	if err := proto.Unmarshal([]byte(wired), tx); err != nil {
		t.Fatal(err)
	}
	return tx
}

func (e *env) countWhere(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(ctxT(t), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertPostedOnce checks that exactly one capital posting of 100 landed.
func (e *env) assertPostedOnce(t *testing.T) {
	t.Helper()
	if n := e.count(t, "transactions"); n != 1 {
		t.Fatalf("%d transactions, want 1", n)
	}
	if n := e.count(t, "entries"); n != 2 {
		t.Fatalf("%d entries, want 2", n)
	}
	if got := e.posted(t, "treasury_usdc"); got != 100 {
		t.Fatalf("treasury_usdc = %d, want 100 (moved exactly once)", got)
	}
	if got := e.posted(t, "equity_capital"); got != 100 {
		t.Fatalf("equity_capital = %d, want 100 (moved exactly once)", got)
	}
	if got := e.assertTrialBalance(t); got != 100 {
		t.Fatalf("trial balance = %d, want 100", got)
	}
	e.requireEventCounts(t, map[string]int{evTxPosted: 1})
}

func TestPostTransaction_DuplicateReturnsStoredResult(t *testing.T) {
	for name, ref := range map[string]map[string]any{"with reference": {"memo": "seed", "n": 5.0}, "without reference": nil, "empty reference": {}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var structRef *structpb.Struct
			if ref != nil {
				structRef = reference(t, ref)
			}
			idempotencytest.Duplicate(t, func() (string, error) {
				resp, err := e.post(ctxT(t), "cap-1", "capital", structRef, debit("treasury_usdc", 100), credit("equity_capital", 100))
				if err != nil {
					return "", err
				}
				return wire(resp.Transaction)
			})
			e.assertPostedOnce(t)
		})
	}
}

func TestPostTransaction_ConcurrentSameKeyOneEffect(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 20, e.postCapital(t, "cap-1"))
	e.assertPostedOnce(t)
}

func TestPostTransaction_ReplayOfReversalReturnsStoredResult(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	orig := e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
	ref := reference(t, map[string]any{"reason": "wrong amount", "authorized_by": "ops-lead"})
	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.client.PostTransaction(ctxT(t), &ledgerv1.PostTransactionRequest{
			IdempotencyKey: "adj-1", Type: "adjustment", BusinessDate: "2026-12-04", Reference: ref, Reverses: orig.Id,
			Entries: []*ledgerv1.Entry{debit("customer:alice", 100), credit("deposit_usdc", 100)},
		})
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	})
	if n := e.count(t, "transactions"); n != 2 {
		t.Fatalf("%d transactions, want 2", n)
	}
	if got := e.posted(t, "customer:alice"); got != 400 {
		t.Fatalf("alice = %d, want 400", got)
	}
}

// A duplicate that passes the key check before the first row lands still writes the reverses index, so the
// conflict must be absorbed there too. One round rarely hits the window, hence the loop.
func TestPostTransaction_ConcurrentReversalReplayReturnsStoredResult(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	ref := reference(t, map[string]any{"reason": "wrong amount", "authorized_by": "ops-lead"})
	for round := range 20 {
		orig := e.mustPost(t, fmt.Sprintf("dep-%d", round), "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
		idempotencytest.Concurrent(t, 20, func() (string, error) {
			resp, err := e.client.PostTransaction(ctxT(t), &ledgerv1.PostTransactionRequest{
				IdempotencyKey: fmt.Sprintf("adj-%d", round), Type: "adjustment", BusinessDate: "2026-12-04", Reference: ref, Reverses: orig.Id,
				Entries: []*ledgerv1.Entry{debit("customer:alice", 100), credit("deposit_usdc", 100)},
			})
			if err != nil {
				return "", fmt.Errorf("round %d: %w (reason %s)", round, err, service.ReasonOf(err))
			}
			return wire(resp.Transaction)
		})
	}
	if n := e.count(t, "transactions"); n != 40 {
		t.Fatalf("%d transactions, want 40 (20 deposits and 20 reversals)", n)
	}
	if got := e.posted(t, "customer:alice"); got != 20*400 {
		t.Fatalf("alice = %d, want %d: each reversal must post once", got, 20*400)
	}
	e.requireEventsMatchState(t)
}

// Documents the gap that a request fingerprint would close (design doc section 9).
func TestPostTransaction_RepeatKeyWithDifferentBodyReturnsFirstResult(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	first := e.mustPost(t, "k-1", "capital", debit("treasury_usdc", 100), credit("equity_capital", 100))

	resp, err := e.post(ctxT(t), "k-1", "deposit_usdc", nil, debit("deposit_usdc", 50), credit("customer:alice", 50))
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(first, resp.Transaction) {
		t.Fatalf("repeat returned %v, want the first result %v", resp.Transaction, first)
	}
	e.assertPostedOnce(t)
	if got := e.posted(t, "customer:alice"); got != 0 {
		t.Fatalf("alice = %d, want 0: the different body must not post", got)
	}
}

func TestPostTransaction_FailedFirstRequestDoesNotBurnKey(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, "customer:alice")
	fix := func() error { return adjust(e, t, "adj-1", debit("customer:alice", 100), credit("suspense", 100)) }

	requireRefusal(t, fix(), codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	if n := e.count(t, "transactions"); n != 0 {
		t.Fatalf("%d transactions after a refused request, want 0: the key's row must roll back", n)
	}

	e.mustPost(t, "cap-1", "capital", debit("treasury_usdc", 100), credit("equity_capital", 100))
	e.mustPost(t, "dep-1", "deposit_usdc", debit("deposit_usdc", 100), credit("customer:alice", 100))
	if err := fix(); err != nil {
		t.Fatalf("the same key after the failure: %v", err)
	}
	if n := e.countWhere(t, "select count(*) from transactions where idempotency_key = 'adj-1'"); n != 1 {
		t.Fatalf("%d rows for adj-1, want 1", n)
	}
	if got := e.posted(t, "customer:alice"); got != 0 {
		t.Fatalf("alice = %d, want 0", got)
	}
	e.assertTrialBalance(t)
}

// holdKey opens a ledger_app transaction that has inserted the idempotency key and not finished, so a
// request sent now must wait on the unique index.
// With withEntries false only the transaction row is inserted, so the commit fails on the balance trigger.
// It returns the open transaction and the ID of the row it inserted.
func (e *env) holdKey(t *testing.T, key string, withEntries bool) (pgx.Tx, string) {
	t.Helper()
	tx, err := e.db.App.Begin(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var id string
	err = tx.QueryRow(ctxT(t), `insert into transactions (idempotency_key, type, business_date, reference)
		values ($1, 'capital', '2026-12-04', '{}') returning id`, key).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if withEntries {
		_, err = tx.Exec(ctxT(t), `insert into entries (transaction_id, account_id, direction, amount_minor)
			select $1, id, case code when 'treasury_usdc' then 'D' else 'C' end, 100
			  from accounts where code in ('treasury_usdc', 'equity_capital')`, id)
		if err != nil {
			t.Fatal(err)
		}
	}
	return tx, id
}

type outcome struct {
	result string
	err    error
}

// sendAndWait sends the request and returns once Postgres shows it blocked on a lock; the result arrives on the channel.
func (e *env) sendAndWait(t *testing.T, call func() (string, error)) <-chan outcome {
	t.Helper()
	done := make(chan outcome, 1)
	go func() { r, err := call(); done <- outcome{r, err} }()
	deadline := time.Now().Add(10 * time.Second)
	for e.countWhere(t, "select count(*) from pg_stat_activity where datname = $1 and wait_event_type = 'Lock'", e.db.Name) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the second request never waited on the idempotency key")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case o := <-done:
		t.Fatalf("the second request returned (%v) before the first finished", o.err)
	default:
	}
	return done
}

// The deterministic form of "one request fails while another with the same key succeeds": the first
// request is held open, the second waits on the key, then the first rolls back or commits.
func TestPostTransaction_ConcurrentFailingAndSucceedingSameKey(t *testing.T) {
	t.Run("first rolls back, second proceeds as the original", func(t *testing.T) {
		e := newEnv(t)
		first, _ := e.holdKey(t, "cap-1", true)
		done := e.sendAndWait(t, e.postCapital(t, "cap-1"))
		if err := first.Rollback(ctxT(t)); err != nil {
			t.Fatal(err)
		}
		if o := <-done; o.err != nil {
			t.Fatalf("the second request after the first rolled back: %v", o.err)
		}
		e.assertPostedOnce(t)
	})

	t.Run("first fails at commit, second proceeds as the original", func(t *testing.T) {
		e := newEnv(t)
		first, _ := e.holdKey(t, "cap-1", false)
		done := e.sendAndWait(t, e.postCapital(t, "cap-1"))
		if err := first.Commit(ctxT(t)); err == nil {
			t.Fatal("a transaction row without entries committed; the balance trigger should refuse it")
		}
		if o := <-done; o.err != nil {
			t.Fatalf("the second request after the first failed at commit: %v", o.err)
		}
		e.assertPostedOnce(t)
	})

	t.Run("first commits, second returns its result", func(t *testing.T) {
		e := newEnv(t)
		first, heldID := e.holdKey(t, "cap-1", true)
		done := e.sendAndWait(t, e.postCapital(t, "cap-1"))
		if err := first.Commit(ctxT(t)); err != nil {
			t.Fatal(err)
		}
		o := <-done
		if o.err != nil {
			t.Fatalf("the second request after the first committed: %v", o.err)
		}
		if got := decode(t, o.result); got.Id != heldID || len(got.Entries) != 2 {
			t.Fatalf("replay returned %v, want the held transaction %s with its 2 entries", got, heldID)
		}
		if n := e.count(t, "transactions"); n != 1 {
			t.Fatalf("%d transactions, want 1", n)
		}
		if got := e.posted(t, "treasury_usdc"); got != 0 {
			t.Fatalf("treasury_usdc = %d: the replay must not post again", got)
		}
	})

	// Whoever reaches the key first wins: a failing request that goes first rolls back and frees the key,
	// one that goes second replays the success. Either order ends with one row and one effect.
	t.Run("racing failing and succeeding requests", func(t *testing.T) {
		e := newEnv(t)
		e.mustCreate(t, "customer:alice")
		var mu sync.Mutex
		var ids, failures []string
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				entries := []*ledgerv1.Entry{debit("suspense", 100), credit("customer:alice", 100)}
				if i%2 == 0 {
					entries = []*ledgerv1.Entry{debit("customer:alice", 100), credit("suspense", 100)}
				}
				resp, err := e.post(ctxT(t), "adj-1", "adjustment",
					reference(t, map[string]any{"reason": "race", "authorized_by": "ops-lead"}), entries...)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failures = append(failures, fmt.Sprintf("%v (reason %s)", status.Code(err), service.ReasonOf(err)))
					return
				}
				ids = append(ids, resp.Transaction.Id)
			}()
		}
		close(start)
		wg.Wait()
		if len(ids) == 0 {
			t.Fatal("no request succeeded")
		}
		for _, id := range ids {
			if id != ids[0] {
				t.Fatalf("successful calls returned different IDs: %v", ids)
			}
		}
		for _, f := range failures {
			if f != "FailedPrecondition (reason REASON_INSUFFICIENT_FUNDS)" {
				t.Fatalf("unexpected failure: %s", f)
			}
		}
		if n := e.count(t, "transactions"); n != 1 {
			t.Fatalf("%d transactions, want 1", n)
		}
		if got := e.posted(t, "customer:alice"); got != 100 {
			t.Fatalf("alice = %d, want 100", got)
		}
		e.assertTrialBalance(t)
		e.requireEventsMatchState(t)
	})
}

func (e *env) createAccount(t *testing.T, code string) func() (string, error) {
	return func() (string, error) {
		resp, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: code})
		if err != nil {
			return "", err
		}
		return wire(resp.Account)
	}
}

func (e *env) assertOneAccount(t *testing.T, code string) {
	t.Helper()
	if n := e.countWhere(t, "select count(*) from accounts where code = $1", code); n != 1 {
		t.Fatalf("%d accounts with code %s, want 1", n, code)
	}
	if n := e.countWhere(t, "select count(*) from balances b join accounts a on a.id = b.account_id where a.code = $1", code); n != 1 {
		t.Fatalf("%d balance rows for %s, want 1", n, code)
	}
	e.requireEventCounts(t, map[string]int{}) // creating an account publishes nothing
}

func TestCreateAccount_DuplicateReturnsSameAccount(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, e.createAccount(t, "customer:alice"))
	e.assertOneAccount(t, "customer:alice")
}

func TestCreateAccount_ConcurrentSameCodeOneAccount(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 20, e.createAccount(t, "customer:alice"))
	e.assertOneAccount(t, "customer:alice")
}
