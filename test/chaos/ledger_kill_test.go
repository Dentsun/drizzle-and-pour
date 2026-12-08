//go:build chaos

package chaos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
	"github.com/Dentsun/drizzle-and-pour/test/load"
)

const (
	tapMinor    = 300
	fundedMinor = 10_000
	probeMinor  = 450
)

// A lost reply is the normal failure: the ledger dies after a hold commits and before PlaceHold replies, the retry under
// the same keys gets the same answers, and the ledger's own retry key (card-auth's hold:<lifecycle>) returns the stored
// hold instead of placing a second (INV-5). A burst over several cards on several accounts.
func TestChaos_LedgerKilledAfterCommit_RetryReturnsStoredHold(t *testing.T) {
	k := ledgerKillBurst(t, 3, 4)

	k.retryEveryTap(t)
	for _, c := range k.custs {
		accountID := k.ledgerAccountID(t, c)
		for _, tp := range k.tapsOf(c) {
			if tp.first.ResponseCode != "00" && tp.first.LifecycleID != k.crashed {
				continue
			}
			got := k.placeAgain(t, accountID, tp)
			rows := k.holdRows(t, accountID)[tp.first.LifecycleID]
			if len(rows) != 1 || rows[0].GetId() != got.GetId() {
				t.Errorf("lifecycle %s: retry returned hold %s, the ledger has %d holds for it (%v), want exactly that one",
					tp.first.LifecycleID, got.GetId(), len(rows), rows)
			}
		}
	}
	k.checkBooks(t)
}

// The same burst on one card: after the crash, the restart and every retry, the card's account holds exactly the
// approved taps, once each, and nothing for the crashed tap or the ones the ledger never answered (INV-6).
func TestChaos_LedgerKilledAfterCommit_NoDuplicateHoldOnTheCard(t *testing.T) {
	k := ledgerKillBurst(t, 1, 8)
	c := k.custs[0]
	k.wantHeldExactlyApproved(t, c, "before the retries")

	k.retryEveryTap(t)
	accountID := k.ledgerAccountID(t, c)
	for _, tp := range k.tapsOf(c) {
		if tp.first.ResponseCode == "00" || tp.first.LifecycleID == k.crashed {
			k.placeAgain(t, accountID, tp)
		}
	}
	k.wantHeldExactlyApproved(t, c, "after the retries")
	k.checkBooks(t)
}

type tap struct {
	cust  harness.Customer
	card  harness.Card
	key   string // network-sim's Idempotency-Key
	first harness.Outcome
}

type ledgerKill struct {
	s           *harness.Stack
	custs       []harness.Customer
	taps        []*tap
	crashed     string // the lifecycle whose hold committed when the ledger exited
	restartedAt time.Time
}

// ledgerKillBurst runs the ledger with its crash point set, taps tapsPerCard times on each of cards cards at once, so
// the first hold to commit kills the ledger before its reply; restarts it; taps the same again on the running ledger;
// and waits until card-auth's void loop has released every hold the network was not told about.
func ledgerKillBurst(t *testing.T, cards, tapsPerCard int) *ledgerKill {
	t.Helper()
	if os.Getenv(harness.ExternalEnv) == "1" {
		t.Skip("host mode only: the harness must own the ledger's process to kill and restart it")
	}
	marker := filepath.Join(t.TempDir(), "ledger-crashed")
	// Every host process inherits these; only the ledger reads them.
	t.Setenv("DRIZZLE_LEDGER_CRASH_POINT", "after_commit_before_reply")
	t.Setenv("DRIZZLE_LEDGER_CRASH_MARKER", marker)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := harness.Start(ctx)
	cancel()
	switch {
	case errors.Is(err, harness.ErrInfraDown) && os.Getenv("CI") == "":
		t.Skip(err)
	case err != nil:
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	t.Cleanup(func() {
		if t.Failed() {
			s.Dump(os.Stderr)
		}
	})
	k := &ledgerKill{s: s}

	// An unfunded card answers 51 only once the ledger itself refused it: the probe for card-auth's way to the ledger.
	probe := s.IssueCard(t, s.NewCustomer(t))
	s.ProbeUntil(t, probe, probeMinor, coffeeShop, "51")
	var wave []*tap
	for range cards {
		cust := s.NewCustomer(t)
		card := s.IssueCard(t, cust)
		s.ProbeUntil(t, card, probeMinor, coffeeShop, "51")
		s.Fund(t, cust, fundedMinor)
		k.custs = append(k.custs, cust)
		for range tapsPerCard {
			wave = append(wave, &tap{cust: cust, card: card})
		}
	}

	k.burst(t, wave)
	code, err := s.WaitExited("ledger", 2*time.Minute)
	if err != nil || code != crashpoint.ExitCode {
		t.Fatalf("ledger: exit %d, %v; want the crash point's exit %d", code, err, crashpoint.ExitCode)
	}
	fired, err := os.ReadFile(marker) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatalf("crash marker: %v", err)
	}
	k.crashed = strings.TrimSpace(string(fired))
	crashedTap := k.tap(k.crashed)
	if crashedTap == nil {
		t.Fatalf("the ledger crashed on lifecycle %q, which is none of the burst's", k.crashed)
	}
	if crashedTap.first.ResponseCode == "00" {
		t.Fatalf("the crashed tap %s was approved: the ledger replied after the crash point", k.crashed)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
	err = s.Restart(ctx, "ledger")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	k.restartedAt = time.Now()
	s.ProbeUntil(t, probe, probeMinor, coffeeShop, "51")

	again := make([]*tap, len(wave))
	for i, tp := range wave {
		again[i] = &tap{cust: tp.cust, card: tp.card}
	}
	k.burst(t, again)
	approved := 0
	for _, tp := range again {
		if tp.first.ResponseCode == "00" {
			approved++
		}
	}
	if approved == 0 {
		t.Fatalf("no tap was approved on the restarted ledger: %v", k.codes())
	}
	t.Logf("burst replies (crashed on %s): %v", k.crashed, k.codes())

	for _, c := range k.custs {
		harness.Eventually(t, "card-auth's void loop releases the holds the network was not told about", 2*time.Minute, func() bool {
			return s.Balance(t, c).Held == k.approvedMinor(c)
		})
	}
	return k
}

// burst sends every tap at once, each under a new key, and records its reply.
func (k *ledgerKill) burst(t *testing.T, taps []*tap) {
	t.Helper()
	for _, tp := range taps {
		tp.key = uuid.NewString()
	}
	errs := k.send(taps, func(tp *tap, o harness.Outcome) error {
		tp.first = o
		return nil
	})
	if errs != nil {
		t.Fatal(errs)
	}
	k.taps = append(k.taps, taps...)
}

// retryEveryTap sends every tap again under its first key, as the network retransmits, and wants the first reply back.
func (k *ledgerKill) retryEveryTap(t *testing.T) {
	t.Helper()
	if err := k.send(k.taps, func(tp *tap, o harness.Outcome) error {
		if o != tp.first {
			return fmt.Errorf("tap %s: retry answered %+v, the first send %+v", tp.key, o, tp.first)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

func (k *ledgerKill) send(taps []*tap, check func(*tap, harness.Outcome) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, tp := range taps {
		wg.Go(func() {
			o, err := k.s.AuthorizeKeyed(ctx, tp.key, tp.card, tapMinor, coffeeShop)
			if err == nil {
				err = check(tp, o)
			}
			mu.Lock()
			defer mu.Unlock()
			errs = append(errs, err)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// placeAgain is card-auth's own retry of a tap's hold, under its key hold:<lifecycle>: it must return the stored hold.
func (k *ledgerKill) placeAgain(t *testing.T, accountID string, tp *tap) *ledgerv1.Hold {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lc := tp.first.LifecycleID
	resp, err := k.s.Ledger.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: "hold:" + lc, AccountId: accountID, LifecycleId: lc,
		Amount: &commonv1.Money{AmountMinor: tapMinor, Currency: "USD"}, ExpiresAt: timestamppb.New(time.Now().Add(7 * 24 * time.Hour)),
	})
	if err != nil {
		t.Fatalf("PlaceHold retry for %s: %v, want the stored hold", lc, err)
	}
	if h := resp.GetHold(); h.GetLifecycleId() != lc || h.GetAuthorizedMinor() != tapMinor {
		t.Fatalf("PlaceHold retry for %s returned %+v, want that lifecycle's hold of %d", lc, h, tapMinor)
	}
	return resp.GetHold()
}

// wantHeldExactlyApproved checks the account holds each approved tap once and nothing else.
func (k *ledgerKill) wantHeldExactlyApproved(t *testing.T, c harness.Customer, when string) {
	t.Helper()
	if held, want := k.s.Balance(t, c).Held, k.approvedMinor(c); held != want {
		t.Errorf("%s: held %d, want %d, the approved taps once each", when, held, want)
	}
	active := map[string]int{}
	for _, h := range k.s.Holds(t, c) {
		active[h.LifecycleID]++
		if h.HeldMinor != tapMinor {
			t.Errorf("%s: hold %s holds %d, want %d", when, h.LifecycleID, h.HeldMinor, tapMinor)
		}
	}
	for _, tp := range k.tapsOf(c) {
		want := 0
		if tp.first.ResponseCode == "00" {
			want = 1
		}
		if got := active[tp.first.LifecycleID]; got != want {
			t.Errorf("%s: lifecycle %s answered %q has %d active holds, want %d", when, tp.first.LifecycleID, tp.first.ResponseCode, got, want)
		}
	}
}

// checkBooks wants the trial balance at zero and the restarted ledger's own invariant check, run after every tap and
// retry, to pass (INV-1 to INV-4).
func (k *ledgerKill) checkBooks(t *testing.T) {
	t.Helper()
	if tb := k.s.TrialBalance(t); !tb.GetBalanced() {
		t.Error("the trial balance is not zero (INV-2)")
	}
	// The job checks at start and then every interval: wait for a check that began after the retries.
	if wait := time.Until(k.restartedAt.Add(harness.InvariantInterval + 15*time.Second)); wait > 0 {
		time.Sleep(wait)
	}
	if inv, checked := load.ParseInvariants(k.s.LedgerMetrics(t)); !checked || !inv.OK || inv.Failures != 0 {
		t.Errorf("the ledger's invariants %+v (checked %v), want ledger_invariant_ok 1 and no failed check", inv, checked)
	}
}

func (k *ledgerKill) ledgerAccountID(t *testing.T, c harness.Customer) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := k.s.Ledger.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: c.LedgerKey}})
	if err != nil {
		t.Fatalf("GetBalance %s: %v", c.LedgerKey, err)
	}
	return resp.GetBalance().GetAccountId()
}

// holdRows lists every hold row on the account, active or not, by lifecycle.
func (k *ledgerKill) holdRows(t *testing.T, accountID string) map[string][]*ledgerv1.Hold {
	t.Helper()
	out := map[string][]*ledgerv1.Hold{}
	for page := ""; ; {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resp, err := k.s.Ledger.ListHolds(ctx, &ledgerv1.ListHoldsRequest{Limit: 200, PageToken: page, AccountId: accountID})
		cancel()
		if err != nil {
			t.Fatalf("ListHolds: %v", err)
		}
		for _, h := range resp.GetHolds() {
			out[h.GetLifecycleId()] = append(out[h.GetLifecycleId()], h)
		}
		if page = resp.GetNextPageToken(); page == "" {
			return out
		}
	}
}

func (k *ledgerKill) tap(lifecycleID string) *tap {
	for _, tp := range k.taps {
		if tp.first.LifecycleID == lifecycleID {
			return tp
		}
	}
	return nil
}

func (k *ledgerKill) tapsOf(c harness.Customer) []*tap {
	var out []*tap
	for _, tp := range k.taps {
		if tp.cust.AccountID == c.AccountID {
			out = append(out, tp)
		}
	}
	return out
}

func (k *ledgerKill) approvedMinor(c harness.Customer) int64 {
	var sum int64
	for _, tp := range k.tapsOf(c) {
		if tp.first.ResponseCode == "00" {
			sum += tapMinor
		}
	}
	return sum
}

func (k *ledgerKill) codes() []string {
	out := make([]string, len(k.taps))
	for i, tp := range k.taps {
		out[i] = tp.first.ResponseCode
	}
	return out
}
