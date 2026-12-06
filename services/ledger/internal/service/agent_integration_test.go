//go:build integration

package service_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"pgregory.net/rapid"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

const (
	acctAlice = "customer:alice"
	acctBot   = "customer:alice:agent:bot"
)

// newAgentEnv has acctAlice with 1000 and an agent sub-account (created through CreateAccount, as accounts-api will).
func newAgentEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.mustCreate(t, acctAlice)
	e.mustCreate(t, acctBot)
	e.mustPost(t, "fund-acctAlice", "deposit_usdc", debit("deposit_usdc", 1000), credit(acctAlice, 1000))
	return e
}

func (e *env) allocate(ctx context.Context, key string, minor int64) (*ledgerv1.PostTransactionResponse, error) {
	return e.post(ctx, key, "agent_allocate", nil, debit(acctAlice, minor), credit(acctBot, minor))
}

func (e *env) agentReturn(ctx context.Context, key string, minor int64) (*ledgerv1.PostTransactionResponse, error) {
	return e.post(ctx, key, "agent_return", nil, debit(acctBot, minor), credit(acctAlice, minor))
}

func (e *env) requireBalances(t *testing.T, want map[string]int64) {
	t.Helper()
	for code, minor := range want {
		if got := e.posted(t, code); got != minor {
			t.Errorf("%s = %d, want %d", code, got, minor)
		}
	}
	e.assertTrialBalance(t)
}

func TestPosting_AgentAllocate_FundsChecked(t *testing.T) {
	insufficient := func(t *testing.T, err error) {
		t.Helper()
		requireRefusal(t, err, codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS)
	}

	t.Run("allocate moves money to the sub-account and return moves it back", func(t *testing.T) {
		e := newAgentEnv(t)
		if _, err := e.allocate(ctxT(t), "alloc-1", 400); err != nil {
			t.Fatal(err)
		}
		e.requireBalances(t, map[string]int64{acctAlice: 600, acctBot: 400})
		if _, err := e.agentReturn(ctxT(t), "ret-1", 150); err != nil {
			t.Fatal(err)
		}
		e.requireBalances(t, map[string]int64{acctAlice: 750, acctBot: 250})
	})

	t.Run("allocate beyond the main account is refused and writes nothing", func(t *testing.T) {
		e := newAgentEnv(t)
		before := e.count(t, "transactions")
		_, err := e.allocate(ctxT(t), "alloc-1", 1001)
		insufficient(t, err)
		if n := e.count(t, "transactions"); n != before {
			t.Fatalf("%d transactions, want %d: a refused allocation must leave no row", n, before)
		}
		e.requireBalances(t, map[string]int64{acctAlice: 1000, acctBot: 0})
	})

	t.Run("allocate cannot spend funds a hold reserves", func(t *testing.T) {
		e := newAgentEnv(t)
		if _, err := e.place(ctxT(t), "hold-1", e.balance(t, acctAlice).AccountId, "L1", 400); err != nil {
			t.Fatal(err)
		}
		_, err := e.allocate(ctxT(t), "alloc-1", 601)
		insufficient(t, err)
		if _, err := e.allocate(ctxT(t), "alloc-2", 600); err != nil {
			t.Fatal(err)
		}
		if b := e.balance(t, acctAlice); b.AvailableMinor != 0 || b.HeldMinor != 400 {
			t.Fatalf("acctAlice available %d held %d, want 0 and 400", b.AvailableMinor, b.HeldMinor)
		}
	})

	t.Run("return beyond the sub-account is refused", func(t *testing.T) {
		e := newAgentEnv(t)
		if _, err := e.allocate(ctxT(t), "alloc-1", 300); err != nil {
			t.Fatal(err)
		}
		_, err := e.agentReturn(ctxT(t), "ret-1", 301)
		insufficient(t, err)
		e.requireBalances(t, map[string]int64{acctAlice: 700, acctBot: 300})
	})

	t.Run("concurrent allocations never overspend", func(t *testing.T) {
		e := newAgentEnv(t)
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok := 0
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := e.allocate(ctxT(t), fmt.Sprintf("alloc-%d", i), 100)
				mu.Lock()
				defer mu.Unlock()
				switch status.Code(err) {
				case codes.OK:
					ok++
				case codes.FailedPrecondition:
				default:
					t.Errorf("call %d: %v", i, err)
				}
			}()
		}
		wg.Wait()
		if ok != 10 {
			t.Fatalf("%d of 20 allocations of 100 succeeded against 1000, want 10", ok)
		}
		e.requireBalances(t, map[string]int64{acctAlice: 0, acctBot: 1000})
	})
}

func TestCreateAccount_RefusesMalformedCodes(t *testing.T) {
	e := newEnv(t)
	before := e.count(t, "accounts")
	for _, code := range []string{
		"customer:a:b", "customer:a:agent:", "customer::agent:x", "customer:bob:agent:m:x", "customer:a:agent:g:agent:h",
		"customer:agent:bot", "customer:bob ", "customer:bob:agent:m ", "customer: bob",
	} {
		_, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: code})
		requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
	}
	if got := e.count(t, "accounts"); got != before {
		t.Fatalf("%d accounts, want %d: a refused code created an account", got, before)
	}
	e.mustCreate(t, "customer:bob")
	e.mustCreate(t, "customer:bob:agent:m")
}

func TestAgentPostings_CrossCustomerRefusedByService(t *testing.T) {
	e := newAgentEnv(t)
	e.mustCreate(t, "customer:bob")
	e.mustCreate(t, "customer:bob:agent:bot")
	invalid := func(err error) {
		t.Helper()
		requireRefusal(t, err, codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING)
	}
	before := e.count(t, "transactions")
	_, err := e.post(ctxT(t), "x-1", "agent_allocate", nil, debit(acctAlice, 100), credit("customer:bob:agent:bot", 100))
	invalid(err)
	_, err = e.post(ctxT(t), "x-2", "agent_return", nil, debit("customer:bob:agent:bot", 100), credit(acctAlice, 100))
	invalid(err)
	_, err = e.post(ctxT(t), "x-3", "agent_allocate", nil, debit(acctAlice, 100), credit("customer:bob", 100))
	invalid(err)
	if n := e.count(t, "transactions"); n != before {
		t.Fatalf("%d transactions, want %d: a refused posting must leave no row", n, before)
	}
	e.requireBalances(t, map[string]int64{acctAlice: 1000, acctBot: 0, "customer:bob": 0, "customer:bob:agent:bot": 0})
}

func TestAgentAllocateReturn_Duplicate(t *testing.T) {
	e := newAgentEnv(t)
	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.allocate(ctxT(t), "alloc-1", 300)
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	})
	e.requireBalances(t, map[string]int64{acctAlice: 700, acctBot: 300})
	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.agentReturn(ctxT(t), "ret-1", 100)
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	})
	e.requireBalances(t, map[string]int64{acctAlice: 800, acctBot: 200})
	for _, typ := range []string{"agent_allocate", "agent_return"} {
		if n := e.countWhere(t, "select count(*) from transactions where type = $1", typ); n != 1 {
			t.Errorf("%d %s transactions, want 1", n, typ)
		}
	}
}

func TestAgentAllocateReturn_Concurrent(t *testing.T) {
	e := newAgentEnv(t)
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		resp, err := e.allocate(ctxT(t), "alloc-1", 300)
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	})
	e.requireBalances(t, map[string]int64{acctAlice: 700, acctBot: 300})
	idempotencytest.Concurrent(t, 20, func() (string, error) {
		resp, err := e.agentReturn(ctxT(t), "ret-1", 100)
		if err != nil {
			return "", err
		}
		return wire(resp.Transaction)
	})
	e.requireBalances(t, map[string]int64{acctAlice: 800, acctBot: 200})
	for _, typ := range []string{"agent_allocate", "agent_return"} {
		if n := e.countWhere(t, "select count(*) from transactions where type = $1", typ); n != 1 {
			t.Errorf("%d %s transactions, want 1", n, typ)
		}
	}
}

// agentOp is one generated call: an allocation or return between customer i's main account and its agent j, or
// (cross) one that names customer k's account on the other side and must be refused.
type agentOp struct {
	ret, cross bool
	i, j, k, n int
	amount     int64
}

const (
	nAgents = 2
)

func genAgentOps() *rapid.Generator[[][]agentOp] {
	op := rapid.Custom(func(t *rapid.T) agentOp {
		return agentOp{
			ret: rapid.Bool().Draw(t, "ret"), cross: rapid.IntRange(0, 3).Draw(t, "cross") == 0,
			i: rapid.IntRange(0, nCustomers-1).Draw(t, "i"), j: rapid.IntRange(0, nAgents-1).Draw(t, "j"),
			k: rapid.IntRange(0, nCustomers-2).Draw(t, "k"), n: rapid.IntRange(0, 2).Draw(t, "n"),
			amount: rapid.Int64Range(1, 400).Draw(t, "amount"),
		}
	})
	return rapid.SliceOfN(rapid.SliceOfN(op, 1, 8), 1, 5)
}

// P6: whatever agent postings are sent, concurrently and across customers, no customer's main account plus agent
// sub-accounts ever changes in total, so no money crossed customers; cross-customer calls are all refused, nobody
// goes below zero, and the books balance.
func TestProperty_AgentPostingsNeverMoveMoneyBetweenCustomers(t *testing.T) {
	e := propEnv(t)
	var c tally
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		agentCode := func(i, j int) string { return fmt.Sprintf("%s:agent:a%d", w.codes[i], j) }
		for i := range nCustomers {
			for j := range nAgents {
				if _, err := e.client.CreateAccount(context.Background(), &ledgerv1.CreateAccountRequest{Code: agentCode(i, j)}); err != nil {
					rt.Fatalf("create %s: %v", agentCode(i, j), err)
				}
			}
		}
		total := func(i int) int64 {
			sum := w.balanceOf(rt, i).PostedMinor
			for j := range nAgents {
				resp, err := e.client.GetBalance(context.Background(), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: agentCode(i, j)}})
				if err != nil {
					rt.Fatalf("balance %s: %v", agentCode(i, j), err)
				}
				sum += resp.Balance.PostedMinor
			}
			return sum
		}
		var before [nCustomers]int64
		for i := range nCustomers {
			before[i] = total(i)
		}

		for _, wave := range genAgentOps().Draw(rt, "waves") {
			errs := make([]error, len(wave))
			var wg sync.WaitGroup
			for idx, o := range wave {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					main, agent := w.codes[o.i], agentCode(o.i, o.j)
					if o.cross {
						other := (o.i + 1 + o.k) % nCustomers
						agent = agentCode(other, o.j)
					}
					typ, d, cr := "agent_allocate", main, agent
					if o.ret {
						typ, d, cr = "agent_return", agent, main
					}
					key := fmt.Sprintf("%s-%s-%v-%d-%d-%d", w.prefix, typ, o.cross, o.i, o.j, o.n)
					_, errs[idx] = w.post(ctx, key, typ, nil, debit(d, o.amount), credit(cr, o.amount))
				}()
			}
			wg.Wait()
			for idx, o := range wave {
				switch code := status.Code(errs[idx]); {
				case o.cross && code != codes.InvalidArgument:
					rt.Fatalf("cross-customer call %+v: got %v, want InvalidArgument", o, errs[idx])
				case !o.cross && code != codes.OK && code != codes.FailedPrecondition:
					rt.Fatalf("call %+v: unexpected %v", o, errs[idx])
				case code == codes.OK && o.ret:
					c.add("agent_return")
				case code == codes.OK:
					c.add("agent_allocate")
				}
			}
		}

		for i := range nCustomers {
			if got := total(i); got != before[i] {
				rt.Fatalf("customer %s total went from %d to %d: agent postings moved money across customers", w.codes[i], before[i], got)
			}
			if b := w.balanceOf(rt, i); b.AvailableMinor < 0 {
				rt.Fatalf("%s available %d after agent postings", w.codes[i], b.AvailableMinor)
			}
			for j := range nAgents {
				resp, err := e.client.GetBalance(context.Background(), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: agentCode(i, j)}})
				if err != nil {
					rt.Fatalf("balance %s: %v", agentCode(i, j), err)
				}
				if resp.Balance.AvailableMinor < 0 {
					rt.Fatalf("%s available %d after agent postings", agentCode(i, j), resp.Balance.AvailableMinor)
				}
			}
		}
		requireTrialBalanced(rt, e)
		requireReplayClean(rt, e)
	})
	c.require(t, "agent_allocate", "agent_return")
}

// A deadlock the database detects must reach the caller as ABORTED, with nothing written, and the same key must then
// succeed. The service locks balance rows in ascending account ID, so it cannot deadlock with itself; the test closes
// the cycle from outside: it holds the higher-ID row, lets the service lock the lower one and block on the higher,
// then asks for the lower one. The service waited first, so Postgres picks it as the victim.
func TestDeadlock_MapsToAborted(t *testing.T) {
	e := newAgentEnv(t)
	ctx := ctxT(t)

	rows, err := e.db.Owner.Query(ctx, `select id::text from accounts where code in ($1, $2) order by id`, acctAlice, acctBot)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 2 {
		t.Fatalf("found %d accounts, want 2", len(ids))
	}
	low, high := ids[0], ids[1]

	blocker, err := e.db.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	// The service waits first, so its backend's 1s timer finds the cycle; the blocker's longer timer keeps it from being picked.
	if _, err := blocker.Exec(ctx, `set local deadlock_timeout = '10s'`); err != nil {
		t.Fatal(err)
	}
	lock := func(id string) error {
		_, err := blocker.Exec(ctx, `select 1 from balances where account_id = $1::uuid for update`, id)
		return err
	}
	if err := lock(high); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := e.allocate(ctx, "alloc-deadlock", 100)
		result <- err
	}()
	waitUntilServiceIsBlockedOnALock(t, e)

	if err := lock(low); err != nil {
		t.Fatalf("the test's own lock request was chosen as the deadlock victim: %v", err)
	}
	err = <-result
	if status.Code(err) != codes.Aborted {
		t.Fatalf("deadlocked call returned %v, want code Aborted", err)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.countWhere(t, "select count(*) from transactions where idempotency_key = 'alloc-deadlock'"); n != 0 {
		t.Fatalf("%d rows for the aborted key, want 0", n)
	}

	if _, err := e.allocate(ctx, "alloc-deadlock", 100); err != nil {
		t.Fatalf("retry with the same key: %v", err)
	}
	e.requireBalances(t, map[string]int64{acctAlice: 900, acctBot: 100})
}

func waitUntilServiceIsBlockedOnALock(t *testing.T, e *env) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		err := e.db.Owner.QueryRow(context.Background(),
			`select count(*) from pg_stat_activity where datname = current_database() and usename = 'ledger_app' and wait_event_type = 'Lock'`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the service call never blocked on the test's lock")
}
