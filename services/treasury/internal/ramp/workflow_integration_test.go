//go:build integration

package ramp_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }

const (
	key   = "ramp:liq:2026-12-04"
	cents = int64(4200)
)

var day = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

// fakeProvider answers Send with a fixed nonce and Await with a fixed hash, after failing with the queued errors.
type fakeProvider struct {
	mu                  sync.Mutex
	sendErrs, awaitErrs []error
	sends, awaits       int
}

const fakeNonce, fakeHash = uint64(7), "0xmined"

func (p *fakeProvider) Send(context.Context, string, int64) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sends++
	if len(p.sendErrs) > 0 {
		err := p.sendErrs[0]
		p.sendErrs = p.sendErrs[1:]
		return 0, err
	}
	return fakeNonce, nil
}

func (p *fakeProvider) Await(context.Context, string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.awaits++
	if len(p.awaitErrs) > 0 {
		err := p.awaitErrs[0]
		p.awaitErrs = p.awaitErrs[1:]
		return "", err
	}
	return fakeHash, nil
}

type wfFixture struct {
	db       *treasurytest.DB
	ledger   *treasurytest.FakeLedger
	bank     *treasurytest.FakeBank
	provider *fakeProvider
	clock    *clock.Fake
}

func newWF(t *testing.T) *wfFixture {
	t.Helper()
	f := &wfFixture{db: treasurytest.New(t), ledger: treasurytest.NewFakeLedger(), bank: treasurytest.NewFakeBank(t),
		provider: &fakeProvider{}, clock: clock.NewFake(time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC))}
	if _, err := ramp.Plan(context.Background(), f.db.AppPool(2), key, day, cents, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

// acts are new activities over the same database, bank, ledger and provider, as a restarted worker would have.
func (f *wfFixture) acts(t *testing.T) *ramp.Activities {
	return &ramp.Activities{Pool: f.db.AppPool(2), Ledger: f.ledger, Bank: ramp.NewBankSim(f.bank.URL), Provider: f.provider, Clock: f.clock}
}

func (f *wfFixture) run(t *testing.T) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ramp.Ramp)
	env.RegisterActivity(f.acts(t))
	env.ExecuteWorkflow(ramp.Ramp, key)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	return env.GetWorkflowError()
}

func (f *wfFixture) order(t *testing.T) db.RampOrder {
	t.Helper()
	o, err := db.New(f.db.Owner).GetRampOrder(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// ledgerEffects is how many postings were made under ledgerKey (repeats replay and make none).
func (f *wfFixture) ledgerEffects(ledgerKey string) int {
	var n int
	for _, p := range f.ledger.Posts() {
		if p.GetIdempotencyKey() == ledgerKey {
			n++
		}
	}
	return n
}

func (f *wfFixture) requireConfirmedOnce(t *testing.T) {
	t.Helper()
	if o := f.order(t); o.Status != ramp.Confirmed || o.ProviderTxHash == nil || *o.ProviderTxHash != fakeHash {
		t.Fatalf("order %+v, want confirmed with the provider's hash", o)
	}
	if n := f.bank.Effects(key); n != 1 {
		t.Fatalf("%d bank debits took money, want 1", n)
	}
	if out, in := f.ledgerEffects(key+":out"), f.ledgerEffects(key+":in"); out != 1 || in != 1 {
		t.Fatalf("%d ramp_out and %d ramp_in postings, want 1 each", out, in)
	}
}

func requireFailedRun(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != ramp.ErrTypeFailed {
		t.Fatalf("workflow error %v, want %s", err, ramp.ErrTypeFailed)
	}
}

// A crash after the bank debit and before ramp_out: a new worker's run debits nothing more.
func TestRamp_BankDebitOnce_AcrossRestart(t *testing.T) {
	f := newWF(t)
	if err := f.acts(t).RampDebit(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	f.requireConfirmedOnce(t)
	if n := f.bank.Requests(key); n != 1 {
		t.Fatalf("%d bank requests, want 1: the debited order is not debited again", n)
	}
}

func TestRamp_Bank503_RetriesNotCounted(t *testing.T) {
	f := newWF(t)
	f.bank.FailNext(http.StatusServiceUnavailable, 2)
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	f.requireConfirmedOnce(t)
	if o := f.order(t); o.Attempts != 0 || f.bank.Requests(key) != 3 {
		t.Fatalf("attempts %d after %d requests, want 0 after 3", o.Attempts, f.bank.Requests(key))
	}
}

func TestRamp_ProviderFailures_ThreeThenFailed(t *testing.T) {
	f := newWF(t)
	f.provider.sendErrs = []error{ramp.ErrFailed, ramp.ErrFailed, ramp.ErrFailed}
	requireFailedRun(t, f.run(t))
	if o := f.order(t); o.Status != ramp.Failed || o.Attempts != 3 {
		t.Fatalf("order %+v, want failed after 3 attempts", o)
	}
	if f.provider.sends != 3 || f.ledgerEffects(key+":in") != 0 {
		t.Fatalf("%d sends and %d ramp_in, want 3 and none", f.provider.sends, f.ledgerEffects(key+":in"))
	}
}

func TestRamp_ProviderFailures_MixedCausesCountTogether(t *testing.T) {
	f := newWF(t)
	f.bank.FailNext(http.StatusUnprocessableEntity, 1)
	f.provider.sendErrs = []error{ramp.ErrFailed, ramp.ErrFailed}
	requireFailedRun(t, f.run(t))
	if o := f.order(t); o.Status != ramp.Failed || o.Attempts != 3 {
		t.Fatalf("order %+v, want failed after one bank refusal and two send failures", o)
	}
}

// Pending provider answers are retried and never counted.
func TestRamp_ProviderPending_RetriedNotCounted(t *testing.T) {
	f := newWF(t)
	f.provider.awaitErrs = []error{ramp.ErrPending, ramp.ErrPending, ramp.ErrPending, ramp.ErrPending}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	f.requireConfirmedOnce(t)
	if o := f.order(t); o.Attempts != 0 {
		t.Fatalf("attempts %d, want 0", o.Attempts)
	}
}

func TestRamp_ResumeRearmsFailed_SameKey_NoSecondDebit(t *testing.T) {
	f := newWF(t)
	f.provider.awaitErrs = []error{ramp.ErrFailed, ramp.ErrFailed, ramp.ErrFailed}
	requireFailedRun(t, f.run(t))
	failedOrder := f.order(t)
	if failedOrder.Status != ramp.Failed || failedOrder.ProviderNonce == nil || *failedOrder.ProviderNonce != int64(fakeNonce) {
		t.Fatalf("order %+v, want failed with the provider's nonce stored", failedOrder)
	}

	o, rearmed, err := ramp.Rearm(context.Background(), f.db.AppPool(1), key, 1, f.clock.Now())
	if err != nil || !rearmed || o.Status != ramp.Pending || o.Attempts != 0 || o.Rearms != 1 {
		t.Fatalf("rearm = %+v, %v, %v; want pending, attempts 0, rearms 1", o, rearmed, err)
	}
	if _, again, err := ramp.Rearm(context.Background(), f.db.AppPool(1), key, 1, f.clock.Now()); err != nil || again {
		t.Fatalf("a second rearm 1 = %v, %v; want nothing re-armed", again, err)
	}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	f.requireConfirmedOnce(t)
	if o := f.order(t); o.IntentKey != key || o.AmountMinor != cents || *o.ProviderNonce != int64(fakeNonce) || o.Rearms != 1 {
		t.Fatalf("order %+v, want the same key, amount and nonce", o)
	}
	if d := f.bank.Debited(key); d != cents {
		t.Fatalf("bank took %d, want %d once", d, cents)
	}
}
