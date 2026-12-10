//go:build integration

package ramp_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

// chainFixture drives the activities by hand with the mock provider on a private Anvil: mining is off there, so a
// workflow run would sit in RampAwait with no blocks.
type chainFixture struct {
	*treasurytest.Env
	bank     *treasurytest.FakeBank
	mock     *ramp.Mock
	provider common.Address
	acts     *ramp.Activities
}

func newChain(t *testing.T) *chainFixture {
	t.Helper()
	e := treasurytest.Start(t)
	f := &chainFixture{Env: e, bank: treasurytest.NewFakeBank(t)}
	f.mock, f.provider = e.RampProvider(t, usdc.BaseFromCents(1_000_000))
	f.acts = &ramp.Activities{Pool: e.Pool, Ledger: e.Ledger, Bank: ramp.NewBankSim(f.bank.URL), Provider: f.mock, Clock: e.Clock}
	if _, err := ramp.Plan(context.Background(), e.Pool, key, day, cents, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *chainFixture) step(t *testing.T, steps ...func(context.Context, string) error) {
	t.Helper()
	for _, s := range steps {
		if err := s(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *chainFixture) order(t *testing.T) db.RampOrder {
	t.Helper()
	o, err := db.New(f.DB.Owner).GetRampOrder(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (f *chainFixture) eventsOf(t *testing.T, typ string) []treasurytest.Event {
	t.Helper()
	var out []treasurytest.Event
	for _, ev := range f.Events(t) {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (f *chainFixture) pendingNonce(t *testing.T) uint64 {
	t.Helper()
	n, err := f.Anvil.Client.PendingNonceAt(context.Background(), f.provider)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRamp_HappyPath_RampInAndEventOnce(t *testing.T) {
	f := newChain(t)
	before := f.Anvil.BalanceOf(f.Treasury)
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut, f.acts.RampSend)
	if _, err := f.acts.RampAwait(context.Background(), key); err == nil {
		t.Fatal("RampAwait before any block: nil, want not final yet")
	}
	f.Anvil.Mine(10)
	hash, err := f.acts.RampAwait(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.acts.RampFinish(context.Background(), key, hash); err != nil {
		t.Fatal(err)
	}

	if o := f.order(t); o.Status != ramp.Confirmed || o.ProviderTxHash == nil || *o.ProviderTxHash != hash || o.ProviderNonce == nil || *o.ProviderNonce != 0 {
		t.Fatalf("order %+v, want confirmed with hash %s and the provider's first nonce", o, hash)
	}
	if n := f.bank.Effects(key); n != 1 || f.bank.Debited(key) != cents {
		t.Fatalf("%d bank debits of %d, want one of %d", n, f.bank.Debited(key), cents)
	}
	if f.Ledger.Calls(key+":out") != 1 || f.Ledger.Calls(key+":in") != 1 {
		t.Fatalf("ramp_out posted %d times, ramp_in %d, want once each", f.Ledger.Calls(key+":out"), f.Ledger.Calls(key+":in"))
	}
	bank, transit, usdcAcct := f.Ledger.Net("bank_cash"), f.Ledger.Net("ramp_in_transit"), f.Ledger.Net("treasury_usdc")
	if bank != -cents || transit != 0 || usdcAcct != cents || bank+transit+usdcAcct != 0 {
		t.Fatalf("bank_cash %d, ramp_in_transit %d, treasury_usdc %d: want -%d, 0, +%d", bank, transit, usdcAcct, cents, cents)
	}
	if got := f.Anvil.BalanceOf(f.Treasury) - before; got != usdc.BaseFromCents(cents) {
		t.Fatalf("treasury got %d base units, want %d", got, usdc.BaseFromCents(cents))
	}
	completed, confirmed := f.eventsOf(t, "ramp.completed"), f.eventsOf(t, "transfer.confirmed")
	if len(completed) != 1 || len(confirmed) != 1 {
		t.Fatalf("%d ramp.completed and %d transfer.confirmed, want one each", len(completed), len(confirmed))
	}
	if ev := completed[0].Payload.(*eventsv1.RampCompleted); completed[0].AggregateType != "transfer" || completed[0].AggregateID != key ||
		ev.GetIntentKey() != key || ev.GetAmountMinor() != cents || ev.GetTxHash() != hash {
		t.Fatalf("ramp.completed %+v %v, want order %s, %d cents, %s on the transfer topic", completed[0], ev, key, cents, hash)
	}
	if ev := confirmed[0].Payload.(*eventsv1.TransferConfirmed); ev.GetKind() != "ramp" || ev.GetFrom() != f.provider.Hex() || ev.GetTo() != f.Treasury.Hex() {
		t.Fatalf("transfer.confirmed %v, want kind ramp from the provider to treasury", ev)
	}
}

// RampFinish run again, including after its commit, posts ramp_in and writes ramp.completed once.
func TestRamp_RampInPostedOnce(t *testing.T) {
	f := newChain(t)
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut, f.acts.RampSend)
	f.Anvil.Mine(10)
	hash, err := f.acts.RampAwait(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	// An earlier attempt posted ramp_in and crashed before the confirm: the order is still sent.
	if _, err := f.Ledger.PostTransaction(context.Background(), &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key + ":in", Type: "ramp_in", BusinessDate: "2026-12-04", Entries: []*ledgerv1.Entry{
			{AccountCode: "treasury_usdc", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: cents},
			{AccountCode: "ramp_in_transit", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: cents},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the retry, then a retry after its commit
		if err := f.acts.RampFinish(context.Background(), key, hash); err != nil {
			t.Fatal(err)
		}
	}
	inPosts := 0
	for _, p := range f.Ledger.Posts() {
		if p.GetIdempotencyKey() == key+":in" {
			inPosts++
		}
	}
	if inPosts != 1 || f.Ledger.Calls(key+":in") != 2 || f.Ledger.Net("treasury_usdc") != cents {
		t.Fatalf("%d ramp_in effects in %d calls, treasury_usdc %d: want one posting of %d, the retry replayed, the late retry none",
			inPosts, f.Ledger.Calls(key+":in"), f.Ledger.Net("treasury_usdc"), cents)
	}
	if n := len(f.eventsOf(t, "ramp.completed")); n != 1 || f.order(t).Status != ramp.Confirmed {
		t.Fatalf("%d ramp.completed, order %s, want one event and confirmed", n, f.order(t).Status)
	}
}

// Five orders of different dates send concurrently: their nonces are the provider's next five, each used once, and
// each attempt is stored before it is sent.
func TestRamp_ProviderNonce_NoGapNoReuse(t *testing.T) {
	f := newChain(t)
	start := f.pendingNonce(t)
	nonces := make([]uint64, 5)
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			nonces[i], errs[i] = f.mock.Send(context.Background(), fmt.Sprintf("ramp:liq:2026-11-%02d", i+1), usdc.BaseFromCents(100))
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	slices.Sort(nonces)
	for i, n := range nonces {
		if n != start+uint64(i) { //nolint:gosec // G115: i < 5
			t.Fatalf("nonces %v, want %d..%d with no gap and no reuse", nonces, start, start+4)
		}
	}
	for i := range 5 {
		k := fmt.Sprintf("ramp:liq:2026-11-%02d", i+1)
		if at := f.Attempts(t, k); len(at) != 1 || at[0].RawTx == nil {
			t.Fatalf("%s attempts %+v, want attempt 1 stored with its bytes", k, at)
		}
	}
	if got := f.pendingNonce(t); got != start+5 {
		t.Fatalf("provider pending nonce %d, want %d: all five sent", got, start+5)
	}
}

// Three injected failures are three counted provider failures: the order ends failed on the third with ramp_failed,
// before any provider transfer is stored or nonce used. The switch is then used up, so the re-armed order sends.
func TestRampProvider_InjectedFailureOpensTheOrderAfterThree(t *testing.T) {
	f := newChain(t)
	f.mock.SetFaults(ramp.Faults{FailNext: 3})
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut)
	var last error
	for range 3 {
		last = f.acts.RampSend(context.Background(), key)
	}
	var appErr *temporal.ApplicationError
	if !errors.As(last, &appErr) || appErr.Type() != ramp.ErrTypeFailed || !appErr.NonRetryable() {
		t.Fatalf("third RampSend: %v, want the non-retryable %s", last, ramp.ErrTypeFailed)
	}
	if o := f.order(t); o.Status != ramp.Failed || o.Attempts != 3 || o.ProviderNonce != nil {
		t.Fatalf("order %+v, want failed after three counted failures with no provider nonce", o)
	}
	if _, err := db.New(f.DB.Owner).GetTransfer(context.Background(), key); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("provider transfer lookup: %v, want none stored", err)
	}
	if n := f.pendingNonce(t); n != 0 || f.bank.Effects(key) != 1 {
		t.Fatalf("provider pending nonce %d, %d bank debits: want 0 and one", n, f.bank.Effects(key))
	}

	if _, rearmed, err := ramp.Rearm(context.Background(), f.Pool, key, 1, f.Clock.Now()); err != nil || !rearmed {
		t.Fatalf("rearm = %v, %v", rearmed, err)
	}
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut, f.acts.RampSend)
	if o := f.order(t); o.Status != ramp.Sent || o.ProviderNonce == nil || *o.ProviderNonce != 0 || f.bank.Effects(key) != 1 {
		t.Fatalf("order %+v, %d bank debits after the re-arm: want sent on the provider's first nonce, one debit", o, f.bank.Effects(key))
	}
}

// A provider transfer that ended unverified has used or blocked its nonce: Send and Await fail at once and never send
// its bytes again, and a re-armed order fails again.
func TestRamp_FinalFailedProviderTransfer_FailsFast(t *testing.T) {
	f := newChain(t)
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut, f.acts.RampSend)
	at := f.Attempts(t, key)[0]
	f.Anvil.DropTx(common.HexToHash(*at.TxHash))
	if _, err := f.DB.Owner.Exec(context.Background(), `update transfers set status = 'unverified' where intent_key = $1`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mock.Send(context.Background(), key, usdc.BaseFromCents(cents)); !errors.Is(err, ramp.ErrFailed) {
		t.Fatalf("Send of an unverified transfer: %v, want ErrFailed", err)
	}
	if _, err := f.mock.Await(context.Background(), key); !errors.Is(err, ramp.ErrFailed) {
		t.Fatalf("Await of an unverified transfer: %v, want ErrFailed", err)
	}
	if n := f.pendingNonce(t); n != 0 {
		t.Fatalf("provider pending nonce %d, want 0: the dropped bytes were never sent again", n)
	}

	for range 3 {
		_, _ = f.acts.RampAwait(context.Background(), key)
	}
	if o := f.order(t); o.Status != ramp.Failed || o.Attempts != 3 {
		t.Fatalf("order %+v, want failed after three fast failures", o)
	}
	if _, rearmed, err := ramp.Rearm(context.Background(), f.Pool, key, 1, f.Clock.Now()); err != nil || !rearmed {
		t.Fatalf("rearm = %v, %v", rearmed, err)
	}
	f.step(t, f.acts.RampDebit, f.acts.RampPostOut)
	for range 3 {
		_ = f.acts.RampSend(context.Background(), key)
	}
	if o := f.order(t); o.Status != ramp.Failed || o.Attempts != 3 || f.bank.Effects(key) != 1 || f.Ledger.Calls(key+":out") != 2 {
		t.Fatalf("order %+v, %d bank effects: want failed again, one debit, ramp_out replayed", o, f.bank.Effects(key))
	}
	if n := f.pendingNonce(t); n != 0 {
		t.Fatalf("provider pending nonce %d after the re-arm, want 0", n)
	}
}
