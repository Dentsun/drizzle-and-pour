//go:build integration

package service_test

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/replay"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

// The properties run 100 random sequences each; RAPID_SEQUENCES=1000 is the nightly run. Each sequence is waves of
// concurrent calls against one shared database, under its own account and key prefix.
func init() {
	n := os.Getenv("RAPID_SEQUENCES")
	if n == "" {
		n = "100"
	}
	if f := flag.Lookup("rapid.checks"); f != nil {
		_ = flag.Set("rapid.checks", n)
	}
}

const (
	nCustomers = 3
	riskyIdx   = nCustomers - 1 // the only customer a clearing, ACH return or capture may overdraw
	nHolds     = 4
)

var propBase = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// op is one generated call. Which fields matter depends on kind; keys derive from them, so two ops with the same
// kind, hold or account and variant n carry the same idempotency key.
type op struct {
	kind   string
	n      int // key variant
	acct   int
	hold   int
	amount int64
	ic     int64
	final  bool
	incN   int // release: void the increment with this key variant when >= 0
	hours  int // expire: as_of is propBase plus this many hours
	bad    int // invalid: which way the call is wrong
}

const (
	kFund      = "fund"
	kClear     = "clearing"
	kACHReturn = "ach_return"
	kRefund    = "refund"
	kAdjust    = "adjustment"
	kCapital   = "capital"
	kInvalid   = "invalid"
	kCreate    = "create"
	kPlace     = "place"
	kIncrement = "increment"
	kRelease   = "release"
	kCapture   = "capture"
	kExpire    = "expire"
)

var (
	allKinds      = []string{kFund, kClear, kACHReturn, kRefund, kAdjust, kCapital, kInvalid, kCreate, kPlace, kIncrement, kRelease, kCapture, kExpire}
	overdrawKinds = map[string]bool{kClear: true, kACHReturn: true, kCapture: true}
)

// weighted repeats the hold calls, which need company (a place before an increment, a hold before its capture) to
// reach their interesting paths.
func weighted(kinds []string) []string {
	var out []string
	for _, k := range kinds {
		n := 1
		switch k {
		case kPlace, kIncrement:
			n = 3
		case kRelease, kCapture:
			n = 2
		}
		for range n {
			out = append(out, k)
		}
	}
	return out
}

func genOp(kinds []string) *rapid.Generator[op] {
	pool := weighted(kinds)
	return rapid.Custom(func(t *rapid.T) op {
		o := op{
			kind:   rapid.SampledFrom(pool).Draw(t, "kind"),
			n:      rapid.IntRange(0, 2).Draw(t, "n"),
			acct:   rapid.IntRange(0, nCustomers-1).Draw(t, "acct"),
			hold:   rapid.IntRange(0, nHolds-1).Draw(t, "hold"),
			amount: rapid.Int64Range(1, 300).Draw(t, "amount"),
			final:  rapid.Bool().Draw(t, "final"),
			incN:   rapid.IntRange(-3, 2).Draw(t, "incN"),
			hours:  rapid.IntRange(0, 4).Draw(t, "hours"),
			bad:    rapid.IntRange(0, 3).Draw(t, "bad"),
		}
		o.ic = rapid.Int64Range(0, o.amount).Draw(t, "ic")
		if overdrawKinds[o.kind] {
			o.acct = riskyIdx
		}
		return o
	})
}

func genWaves(kinds []string) *rapid.Generator[[][]op] {
	return rapid.SliceOfN(rapid.SliceOfN(genOp(kinds), 1, 8), 1, 6)
}

// world is one sequence's accounts and key prefix inside a shared database.
type world struct {
	e      *env
	tally  *tally
	prefix string
	ids    [nCustomers]string
	codes  [nCustomers]string
}

var seqCounter struct {
	sync.Mutex
	n int
}

// tally counts the calls that succeeded, by kind, across a property's sequences, so a property that stops reaching a
// code path (a generator drifting into refusals only) fails instead of passing vacuously.
type tally struct {
	mu sync.Mutex
	ok map[string]int
}

func (c *tally) add(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok == nil {
		c.ok = map[string]int{}
	}
	c.ok[kind]++
}

func (c *tally) require(t *testing.T, kinds ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Logf("succeeded calls by kind: %v", c.ok)
	for _, k := range kinds {
		if c.ok[k] == 0 {
			t.Errorf("no %s call ever succeeded: the property did not exercise it (%v)", k, c.ok)
		}
	}
}

func newWorld(t *rapid.T, e *env, c *tally) *world {
	seqCounter.Lock()
	seqCounter.n++
	prefix := fmt.Sprintf("s%d", seqCounter.n)
	seqCounter.Unlock()
	w := &world{e: e, tally: c, prefix: prefix}
	ctx := context.Background()
	// Scarce funds are what make a missing funds check show: with plenty, no sequence ever asks for more than there is.
	funds := rapid.Int64Range(50, 600).Draw(t, "funds")
	for i := range nCustomers {
		w.codes[i] = fmt.Sprintf("customer:%s-%d", prefix, i)
		resp, err := e.client.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: w.codes[i]})
		if err != nil {
			t.Fatalf("create %s: %v", w.codes[i], err)
		}
		w.ids[i] = resp.Account.Id
		_, err = e.client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
			IdempotencyKey: prefix + "-seed-" + w.codes[i], Type: "deposit_usdc", BusinessDate: "2026-12-04",
			Entries: []*ledgerv1.Entry{debit("deposit_usdc", funds), credit(w.codes[i], funds)},
		})
		if err != nil {
			t.Fatalf("fund %s: %v", w.codes[i], err)
		}
	}
	return w
}

func (w *world) key(kind string, o op) string {
	switch kind {
	case kPlace, kIncrement, kRelease, kCapture:
		return fmt.Sprintf("%s-%s-L%d-%d", w.prefix, kind, o.hold, o.n)
	}
	return fmt.Sprintf("%s-%s-%d-%d", w.prefix, kind, o.acct, o.n)
}

func (w *world) lifecycle(o op) string { return fmt.Sprintf("%s-L%d", w.prefix, o.hold) }

func (w *world) holdAccount(o op) int { return o.hold % nCustomers }

// propOutcome is what an applied op did: ok means the call succeeded, ref identifies its result.
type propOutcome struct {
	ok  bool
	ref string
	err error // set only for an error no correct ledger returns
}

// apply runs one op. A refusal is a normal propOutcome; Internal, Unknown and Aborted (a deadlock, say) are not,
// and come back in propOutcome.err for the property to fail on from its own goroutine.
func (w *world) apply(o op) propOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ref, err := w.call(ctx, o)
	switch status.Code(err) {
	case codes.OK:
		return propOutcome{ok: true, ref: ref}
	case codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition, codes.AlreadyExists:
		return propOutcome{}
	default:
		return propOutcome{err: fmt.Errorf("%s %+v: unexpected %w", o.kind, o, err)}
	}
}

func (w *world) post(ctx context.Context, key, typ string, ref map[string]any, entries ...*ledgerv1.Entry) (string, error) {
	req := &ledgerv1.PostTransactionRequest{IdempotencyKey: key, Type: typ, BusinessDate: "2026-12-04", Entries: entries}
	if ref != nil {
		var err error
		if req.Reference, err = structpb.NewStruct(ref); err != nil {
			return "", err
		}
	}
	resp, err := w.e.client.PostTransaction(ctx, req)
	return resp.GetTransaction().GetId(), err
}

func (w *world) call(ctx context.Context, o op) (string, error) {
	c := w.e.client
	code := w.codes[o.acct]
	switch o.kind {
	case kCreate:
		resp, err := c.CreateAccount(ctx, &ledgerv1.CreateAccountRequest{Code: fmt.Sprintf("customer:%s-extra-%d", w.prefix, o.n)})
		return resp.GetAccount().GetId(), err
	case kFund:
		return w.post(ctx, w.key(o.kind, o), "deposit_usdc", nil, debit("deposit_usdc", o.amount), credit(code, o.amount))
	case kClear:
		return w.post(ctx, w.key(o.kind, o), "clearing", nil, clearingEntries(code, o.amount, o.ic)...)
	case kACHReturn:
		return w.post(ctx, w.key(o.kind, o), "ach_return", nil, debit(code, o.amount), credit("bank_cash", o.amount))
	case kRefund:
		return w.post(ctx, w.key(o.kind, o), "refund", nil, debit("network_payable", o.amount), credit(code, o.amount))
	case kAdjust:
		ref := map[string]any{"reason": "property", "authorized_by": "rapid"}
		if o.final {
			return w.post(ctx, w.key(o.kind, o), "adjustment", ref, debit(code, o.amount), credit("suspense", o.amount))
		}
		return w.post(ctx, w.key(o.kind, o), "adjustment", ref, debit("suspense", o.amount), credit(code, o.amount))
	case kCapital:
		return w.post(ctx, w.key(o.kind, o), "capital", nil, debit("treasury_usdc", o.amount), credit("equity_capital", o.amount))
	case kInvalid:
		return w.invalid(ctx, o)
	case kPlace:
		resp, err := c.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
			IdempotencyKey: w.key(o.kind, o), AccountId: w.ids[w.holdAccount(o)], LifecycleId: w.lifecycle(o), Amount: usd(o.amount),
			ExpiresAt: timestamppb.New(propBase.Add(time.Duration(o.hold%3+1) * time.Hour)),
		})
		return resp.GetHold().GetId(), err
	case kIncrement:
		resp, err := c.IncrementHold(ctx, &ledgerv1.IncrementHoldRequest{IdempotencyKey: w.key(o.kind, o), LifecycleId: w.lifecycle(o), Amount: usd(o.amount)})
		return resp.GetHold().GetId(), err
	case kRelease:
		req := &ledgerv1.ReleaseHoldRequest{IdempotencyKey: w.key(o.kind, o), LifecycleId: w.lifecycle(o)}
		if o.incN >= 0 {
			req.IncrementKey = w.key(kIncrement, op{hold: o.hold, n: o.incN})
		} else if o.final {
			req.AmountMinor = o.amount
		}
		resp, err := c.ReleaseHold(ctx, req)
		return resp.GetHold().GetId(), err
	case kCapture:
		resp, err := c.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
			IdempotencyKey: w.key(o.kind, o), LifecycleId: w.lifecycle(o), AccountId: w.ids[riskyIdx], Amount: usd(o.amount),
			InterchangeMinor: o.ic, Final: o.final, BusinessDate: "2026-12-04",
		})
		return resp.GetTransaction().GetId(), err
	case kExpire:
		resp, err := c.ExpireHolds(ctx, &ledgerv1.ExpireHoldsRequest{AsOf: timestamppb.New(propBase.Add(time.Duration(o.hours) * time.Hour))})
		return fmt.Sprint(len(resp.GetHolds())), err
	}
	return "", fmt.Errorf("unknown op kind %q", o.kind)
}

func clearingEntries(code string, amount, ic int64) []*ledgerv1.Entry {
	entries := []*ledgerv1.Entry{debit(code, amount)}
	if amount > ic {
		entries = append(entries, credit("network_payable", amount-ic))
	}
	if ic > 0 {
		entries = append(entries, credit("interchange_revenue", ic))
	}
	return entries
}

// invalid sends a call the ledger must refuse. The caller counts any success as a failure of the property.
func (w *world) invalid(ctx context.Context, o op) (string, error) {
	code := w.codes[o.acct]
	key := w.key(o.kind, o)
	switch o.bad {
	case 0:
		return w.post(ctx, key, "deposit_usdc", nil, debit("deposit_usdc", o.amount), credit(code, o.amount+1))
	case 1:
		return w.post(ctx, key, "no_such_type", nil, debit("deposit_usdc", o.amount), credit(code, o.amount))
	case 2:
		return w.post(ctx, key, "deposit_usdc", nil, debit("deposit_usdc", o.amount))
	}
	return w.post(ctx, key, "clearing", nil, debit("treasury_usdc", o.amount), credit("equity_capital", o.amount))
}

// runWaves applies each wave's ops concurrently and the waves one after another. Invalid calls that succeed fail the property.
func (w *world) runWaves(t *rapid.T, waves [][]op) []applied {
	var out []applied
	for _, wave := range waves {
		results := make([]propOutcome, len(wave))
		var wg sync.WaitGroup
		for i, o := range wave {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = w.apply(o)
			}()
		}
		wg.Wait()
		for i, o := range wave {
			if results[i].err != nil {
				t.Fatalf("%v", results[i].err)
			}
			if o.kind == kInvalid && results[i].ok {
				t.Fatalf("invalid call %+v was accepted", o)
			}
			if results[i].ok {
				w.tally.add(o.kind)
			}
			out = append(out, applied{o, results[i]})
		}
	}
	return out
}

type applied struct {
	op  op
	res propOutcome
}

func (w *world) balanceOf(t *rapid.T, i int) *ledgerv1.Balance {
	resp, err := w.e.client.GetBalance(context.Background(), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: w.ids[i]}})
	if err != nil {
		t.Fatalf("balance %s: %v", w.codes[i], err)
	}
	return resp.Balance
}

// propEnv is the one database a property's sequences share.
func propEnv(t *testing.T) *env { return newEnv(t) }

func requireTrialBalanced(t *rapid.T, e *env) {
	resp, err := e.client.TrialBalance(context.Background(), &ledgerv1.TrialBalanceRequest{})
	if err != nil {
		t.Fatalf("trial balance: %v", err)
	}
	if !resp.Balanced {
		t.Fatalf("books do not balance: debit-normal %d, credit-normal %d", resp.DebitNormalMinor, resp.CreditNormalMinor)
	}
}

func requireReplayClean(t *rapid.T, e *env) {
	r, err := replay.Check(context.Background(), e.db.App)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !r.OK() {
		t.Fatalf("replay found %d mismatches, first: %v", len(r.Mismatches), r.Mismatches[0])
	}
}

// P1: whatever is posted, held and refused, concurrently, the books balance and every committed transaction balances.
func TestProperty_BooksBalance(t *testing.T) {
	e := propEnv(t)
	var c tally
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		w.runWaves(rt, genWaves(allKinds).Draw(rt, "waves"))
		requireTrialBalanced(rt, e)
		requireReplayClean(rt, e)
	})
	c.require(t, kPlace, kRelease, kCapture, kExpire, kFund, kClear, kAdjust)
}

// P2: a customer that no clearing, ACH return or capture touches never has available funds below zero, at any
// moment: an observer reads the safe customers' balances throughout and once more at the end.
func TestProperty_NoOverspend(t *testing.T) {
	e := propEnv(t)
	var c tally
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		stop := make(chan struct{})
		var watched sync.WaitGroup
		watched.Add(1)
		var breach string
		go func() {
			defer watched.Done()
			for {
				for i := range riskyIdx {
					resp, err := e.client.GetBalance(context.Background(), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: w.ids[i]}})
					if err == nil && resp.Balance.AvailableMinor < 0 && breach == "" {
						breach = fmt.Sprintf("%s available %d (posted %d, held %d)", w.codes[i], resp.Balance.AvailableMinor, resp.Balance.PostedMinor, resp.Balance.HeldMinor)
					}
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		w.runWaves(rt, genWaves(allKinds).Draw(rt, "waves"))
		close(stop)
		watched.Wait()
		if breach != "" {
			rt.Fatalf("a customer no overdraw-capable call touched went negative: %s", breach)
		}
		for i := range riskyIdx {
			if b := w.balanceOf(rt, i); b.AvailableMinor < 0 || b.HeldMinor < 0 {
				rt.Fatalf("%s ended with available %d, held %d", w.codes[i], b.AvailableMinor, b.HeldMinor)
			}
		}
		e.db.AssertHeldMatchesActiveHolds(rt)
	})
	c.require(t, kPlace, kRelease, kCapture, kExpire, kFund, kClear, kAdjust)
}

// snapshot is every table the ledger writes, as one comparable string; balances' version and holds' updated_at
// change on any write, so a call that touched a row without changing its value still shows.
func (e *env) snapshot(t ledgertest.TB) string {
	t.Helper()
	var parts []string
	for _, table := range []string{"transactions", "entries", "holds", "hold_events", "outbox"} {
		parts = append(parts, fmt.Sprintf("%s=%d", table, e.count2(t, table)))
	}
	for _, q := range []string{
		`select coalesce(string_agg(account_id || ':' || posted_minor || ':' || held_minor || ':' || version, ',' order by account_id), '') from balances`,
		`select coalesce(string_agg(id || ':' || status || ':' || authorized_minor || ':' || captured_minor || ':' || held_minor || ':' || updated_at, ',' order by id), '') from holds`,
	} {
		var s string
		if err := e.db.Owner.QueryRow(context.Background(), q).Scan(&s); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "|")
}

func (e *env) count2(t ledgertest.TB, table string) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// P3: sending the calls that succeeded again, concurrently and with the same keys, succeeds again and changes nothing.
// An ExpireHolds repeat is left out of the replay: a hold placed after the first call may now be due, and expiring it is
// correct. It gets its own check at the end: the same as_of twice expires nothing the second time.
func TestProperty_IdempotentReplay(t *testing.T) {
	e := propEnv(t)
	var c tally
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		done := w.runWaves(rt, genWaves(allKinds).Draw(rt, "waves"))
		before := e.snapshot(rt)

		var again []op
		var firstRef []string
		for _, a := range done {
			// A void of an increment that found no hold left no trace (ReleaseHold documents it), so a repeat after
			// the hold appeared is a first call, not a replay.
			noTrace := a.op.kind == kRelease && a.op.incN >= 0 && a.res.ref == ""
			if a.res.ok && a.op.kind != kExpire && !noTrace && rapid.Bool().Draw(rt, "replay") {
				again = append(again, a.op)
				firstRef = append(firstRef, a.res.ref)
			}
		}
		for i, r := range w.runWaves(rt, [][]op{again}) {
			if !r.res.ok {
				rt.Fatalf("replay of %+v was refused after it succeeded once", r.op)
			}
			if r.res.ref != firstRef[i] {
				rt.Fatalf("replay of %+v returned %q, the first call returned %q", r.op, r.res.ref, firstRef[i])
			}
		}
		if after := e.snapshot(rt); after != before {
			rt.Fatalf("a replay changed the ledger:\nbefore %s\nafter  %s", before, after)
		}

		expire := op{kind: kExpire, hours: 4}
		w.runWaves(rt, [][]op{{expire}})
		before = e.snapshot(rt)
		if r := w.runWaves(rt, [][]op{{expire}})[0].res; !r.ok || r.ref != "0" {
			rt.Fatalf("a second ExpireHolds with the same as_of: %+v, want ok and no holds", r)
		}
		if after := e.snapshot(rt); after != before {
			rt.Fatalf("a repeated ExpireHolds changed the ledger:\nbefore %s\nafter  %s", before, after)
		}
		requireReplayClean(rt, e)
	})
	c.require(t, kPlace, kRelease, kCapture, kExpire, kFund, kClear, kAdjust)
}

// holdWatcher polls ListHolds and fails when a hold that reached a final state is seen in any other state afterwards.
type holdWatcher struct {
	mu      sync.Mutex
	seen    map[string]ledgerv1.HoldStatus
	problem string
}

func (h *holdWatcher) sweep(e *env) {
	token := ""
	for {
		resp, err := e.client.ListHolds(context.Background(), &ledgerv1.ListHoldsRequest{Limit: 200, PageToken: token})
		if err != nil {
			return
		}
		h.mu.Lock()
		for _, hold := range resp.Holds {
			prev, ok := h.seen[hold.Id]
			switch {
			case ok && prev != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE && hold.Status != prev:
				h.problem = fmt.Sprintf("hold %s went from %s to %s", hold.LifecycleId, prev, hold.Status)
			case hold.Status != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE && hold.HeldMinor != 0:
				h.problem = fmt.Sprintf("hold %s is %s but still holds %d", hold.LifecycleId, hold.Status, hold.HeldMinor)
			}
			h.seen[hold.Id] = hold.Status
		}
		h.mu.Unlock()
		if resp.NextPageToken == "" {
			return
		}
		token = resp.NextPageToken
	}
}

// P4: a hold ends in one of captured, reversed or expired and never leaves it; a final state holds no funds, and the
// capture events add up to the captured amount.
func TestProperty_HoldStateMachine(t *testing.T) {
	e := propEnv(t)
	var c tally
	kinds := []string{kFund, kPlace, kIncrement, kRelease, kCapture, kExpire}
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		watch := &holdWatcher{seen: map[string]ledgerv1.HoldStatus{}}
		stop := make(chan struct{})
		var watched sync.WaitGroup
		watched.Add(1)
		go func() {
			defer watched.Done()
			for {
				watch.sweep(e)
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		w.runWaves(rt, genWaves(kinds).Draw(rt, "waves"))
		close(stop)
		watched.Wait()
		watch.sweep(e)
		if watch.problem != "" {
			rt.Fatalf("%s", watch.problem)
		}

		rows, err := e.db.Owner.Query(context.Background(), `
			select h.lifecycle_id, h.status, h.held_minor, h.captured_minor,
			       coalesce(sum(he.amount_minor) filter (where he.kind = 'capture'), 0)
			  from holds h left join hold_events he on he.hold_id = h.id
			 where h.lifecycle_id like $1 group by h.id`, w.prefix+"-%")
		if err != nil {
			rt.Fatalf("%v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var lifecycle, state string
			var held, captured, capturedEvents int64
			if err := rows.Scan(&lifecycle, &state, &held, &captured, &capturedEvents); err != nil {
				rt.Fatalf("%v", err)
			}
			switch {
			case state != "active" && held != 0:
				rt.Fatalf("hold %s is %s with %d still held", lifecycle, state, held)
			case captured != capturedEvents:
				rt.Fatalf("hold %s captured_minor %d, its capture events add up to %d", lifecycle, captured, capturedEvents)
			case state == "captured" && captured == 0:
				rt.Fatalf("hold %s is captured with nothing captured", lifecycle)
			}
		}
		if err := rows.Err(); err != nil {
			rt.Fatalf("%v", err)
		}
		e.db.AssertHeldMatchesActiveHolds(rt)
		requireReplayClean(rt, e)
	})
	c.require(t, kPlace, kIncrement, kRelease, kCapture, kExpire)
}

// P5: balances and holds rebuilt from entries and hold events equal what is stored, and the as_of reads of the latest
// instant agree with the stored balances.
func TestProperty_ReplayMatchesStored(t *testing.T) {
	e := propEnv(t)
	var c tally
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		w.runWaves(rt, genWaves(allKinds).Draw(rt, "waves"))
		requireReplayClean(rt, e)

		var last time.Time
		if err := e.db.Owner.QueryRow(context.Background(), `select max(created_at) from transactions`).Scan(&last); err != nil {
			rt.Fatalf("%v", err)
		}
		cut := timestamppb.New(last)
		stored, err := e.client.TrialBalance(context.Background(), &ledgerv1.TrialBalanceRequest{})
		if err != nil {
			rt.Fatalf("%v", err)
		}
		rebuilt, err := e.client.TrialBalance(context.Background(), &ledgerv1.TrialBalanceRequest{AsOf: cut})
		if err != nil {
			rt.Fatalf("%v", err)
		}
		posted := map[string]int64{}
		for _, a := range rebuilt.Accounts {
			posted[a.AccountCode] = a.PostedMinor
		}
		var diffs []string
		for _, a := range stored.Accounts {
			if posted[a.AccountCode] != a.PostedMinor {
				diffs = append(diffs, fmt.Sprintf("%s stored %d rebuilt %d", a.AccountCode, a.PostedMinor, posted[a.AccountCode]))
			}
		}
		sort.Strings(diffs)
		if len(diffs) > 0 {
			rt.Fatalf("as_of the last transaction differs from the stored balances: %v", diffs)
		}
	})
	c.require(t, kPlace, kRelease, kCapture, kExpire, kFund, kClear, kAdjust)
}

const nIncrements = 4

// voidOp is one call of the voids property: an increment, or a void of increment i under release key variant r.
type voidOp struct {
	void bool
	i, r int
}

// P6: a void releases exactly the increment it names, once: however many release keys void the same increment, in
// whatever order and concurrency, the hold keeps its base amount plus the increments that landed and were not voided.
func TestProperty_VoidsReleaseOnlyTheIncrementsTheyName(t *testing.T) {
	e := propEnv(t)
	var c tally
	genVoidOp := rapid.Custom(func(t *rapid.T) voidOp {
		return voidOp{
			void: rapid.Bool().Draw(t, "void"),
			i:    rapid.IntRange(0, nIncrements-1).Draw(t, "i"),
			r:    rapid.IntRange(0, 3).Draw(t, "r"),
		}
	})
	rapid.Check(t, func(rt *rapid.T) {
		w := newWorld(rt, e, &c)
		ctx := context.Background()
		if _, err := w.post(ctx, w.prefix+"-topup", "deposit_usdc", nil, debit("deposit_usdc", 1_000_000), credit(w.codes[0], 1_000_000)); err != nil {
			rt.Fatalf("top up: %v", err)
		}
		base := rapid.Int64Range(1, 500).Draw(rt, "base")
		lifecycle := w.prefix + "-L0"
		if _, err := e.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
			IdempotencyKey: w.prefix + "-place", AccountId: w.ids[0], LifecycleId: lifecycle, Amount: usd(base),
			ExpiresAt: timestamppb.New(propBase.Add(time.Hour)),
		}); err != nil {
			rt.Fatalf("place: %v", err)
		}
		var amt [nIncrements]int64
		for i := range amt {
			amt[i] = rapid.Int64Range(1, 300).Draw(rt, "amount")
		}
		incKey := func(i int) string { return fmt.Sprintf("%s-inc-%d", w.prefix, i) }

		var landed, voided [nIncrements]bool
		voidedBy := [nIncrements]map[int]bool{}
		for waveNo, wave := range genVoidWaves(genVoidOp).Draw(rt, "waves") {
			type result struct {
				ok  bool
				bad error // a refusal no correct ledger returns
			}
			results := make([]result, len(wave))
			var wg sync.WaitGroup
			for n, o := range wave {
				wg.Add(1)
				go func() {
					defer wg.Done()
					cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					var err error
					if o.void {
						_, err = e.client.ReleaseHold(cctx, &ledgerv1.ReleaseHoldRequest{
							IdempotencyKey: fmt.Sprintf("%s-void-%d-%d", w.prefix, o.i, o.r), LifecycleId: lifecycle, IncrementKey: incKey(o.i),
						})
					} else {
						_, err = e.client.IncrementHold(cctx, &ledgerv1.IncrementHoldRequest{IdempotencyKey: incKey(o.i), LifecycleId: lifecycle, Amount: usd(amt[o.i])})
					}
					results[n].ok = err == nil
					if err != nil && (o.void || service.ReasonOf(err) != commonv1.Reason_REASON_LIFECYCLE_REVERSED) {
						results[n].bad = fmt.Errorf("%+v: %w", o, err)
					}
				}()
			}
			wg.Wait()
			var fresh []voidOp // merged into voidedBy after the wave: a second void needs an earlier wave
			for n, o := range wave {
				if results[n].bad != nil {
					rt.Fatalf("wave %d: unexpected refusal %v", waveNo, results[n].bad)
				}
				switch {
				case !results[n].ok:
				case !o.void:
					landed[o.i] = true
					c.add("increment")
				default:
					voided[o.i] = true
					c.add("void")
					for r := range voidedBy[o.i] {
						if landed[o.i] && r != o.r { // a tombstone's second void released nothing before ADR 0037 either
							c.add("second void")
							break
						}
					}
					fresh = append(fresh, o)
				}
			}
			for _, o := range fresh {
				if voidedBy[o.i] == nil {
					voidedBy[o.i] = map[int]bool{}
				}
				voidedBy[o.i][o.r] = true
			}
			var held int64
			if err := e.db.Owner.QueryRow(ctx, `select held_minor from holds where lifecycle_id = $1`, lifecycle).Scan(&held); err != nil {
				rt.Fatalf("%v", err)
			}
			if held < base {
				rt.Fatalf("after wave %d the hold holds %d, below its base %d", waveNo, held, base)
			}
		}

		want, wantVoided := base, int64(0)
		for i := range amt {
			switch {
			case landed[i] && voided[i]:
				wantVoided += amt[i]
			case landed[i]:
				want += amt[i]
			}
		}
		var held, authorized, reversed int64
		if err := e.db.Owner.QueryRow(ctx, `select held_minor, authorized_minor from holds where lifecycle_id = $1`, lifecycle).Scan(&held, &authorized); err != nil {
			rt.Fatalf("%v", err)
		}
		if err := e.db.Owner.QueryRow(ctx, `
			select coalesce(sum(he.amount_minor), 0)::bigint from hold_events he join holds h on h.id = he.hold_id
			 where h.lifecycle_id = $1 and he.kind = 'reverse'`, lifecycle).Scan(&reversed); err != nil {
			rt.Fatalf("%v", err)
		}
		if held != want || authorized != want {
			rt.Fatalf("hold held %d, authorized %d, want both %d (landed %v, voided %v)", held, authorized, want, landed, voided)
		}
		if b := w.balanceOf(rt, 0); b.HeldMinor != want {
			rt.Fatalf("account held %d, want %d", b.HeldMinor, want)
		}
		if reversed != wantVoided {
			rt.Fatalf("reverse events add up to %d, want %d", reversed, wantVoided)
		}
		requireReplayClean(rt, e)
		e.db.AssertHeldMatchesActiveHolds(rt)
	})
	c.require(t, "increment", "void", "second void")
}

func genVoidWaves(op *rapid.Generator[voidOp]) *rapid.Generator[[][]voidOp] {
	return rapid.SliceOfN(rapid.SliceOfN(op, 1, 8), 1, 6)
}
