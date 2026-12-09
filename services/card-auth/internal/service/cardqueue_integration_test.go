//go:build integration

package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

func sameCardBurst(n int) []tap {
	taps := make([]tap, n)
	for i := range taps {
		taps[i] = tap{lifecycle: lc(i + 1), stan: stanOf(i + 1), amount: 500}
	}
	return taps
}

func tally(codes []string) map[string]int {
	counts := map[string]int{}
	for _, c := range codes {
		counts[c]++
	}
	return counts
}

// While one tap of a card is inside policy, the card's other taps wait in card-auth, claimed but holding no call: the
// wait cannot count against a policy or ledger budget, or hold a row there.
func TestAuth_SameCardBurst_WaitersStayOutOfPolicy(t *testing.T) {
	e := newEnv(t, 500, roomyOptions())
	release := make(chan struct{})
	var calls, inPolicy, peak atomic.Int32
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		storeMax(&peak, inPolicy.Add(1))
		defer inPolicy.Add(-1)
		if calls.Add(1) == 1 {
			<-release
		}
		return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-1", LedgerAccountId: "ledger-1", DecisionId: "dec-1"}, nil
	})
	done := make(chan []string, 1)
	go func() { done <- e.sendAllTaps(e.client(), sameCardBurst(20)) }()

	eventually(t, "every tap claimed", func() bool { return e.rowCount() == 20 })
	eventually(t, "the first tap in policy", func() bool { return calls.Load() >= 1 })
	close(release)
	counts := tally(<-done)

	if p := peak.Load(); p != 1 {
		t.Errorf("%d taps in policy at once, want 1", p)
	}
	if counts["00"] != 1 || counts["51"] != 19 {
		t.Errorf("reply codes %v, want one 00 and nineteen 51", counts)
	}
}

func storeMax(peak *atomic.Int32, n int32) {
	for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
	}
}

// A tap whose turn would come with less than a policy budget left cannot finish its calls: it is answered 91 when
// that time comes, without calling policy.
func TestAuth_SameCardBurst_TapOutOfTimeInLineMakesNoCall(t *testing.T) {
	opts := roomyOptions()
	opts.Deadline, opts.PolicyBudget, opts.LedgerBudget = 300*time.Millisecond, 250*time.Millisecond, 50*time.Millisecond
	e := newEnv(t, 1_000_000, opts)
	e.policy.SetDelay(time.Second) // the leader holds the line until its policy budget ends
	leader, follower := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}, tap{lifecycle: lc(2), stan: stanOf(2), amount: 450}

	led := make(chan string, 1)
	go func() {
		r, err := trySend(e.client(), leader.msg(), 5*time.Second)
		c, _ := replyCodes(r, err)
		led <- c
	}()
	eventually(t, "the leader to reach policy", func() bool { return len(e.policy.AuthorizeRequests()) == 1 })

	if c := code(e.send(e.client(), follower.msg())); c != "91" {
		t.Errorf("tap out of time in line: code %s, want 91", c)
	}
	<-led
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls, want only the leader's", got)
	}
}

// A tap refused by a rule that needs no call does not wait behind the card's leader.
func TestAuth_SameCardBurst_RuleRefusalSkipsTheLine(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	release := make(chan struct{})
	e.policy.SetAuthorize(func(*policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
		<-release
		return &policyv1.AuthorizeResponse{Approved: true, AccountId: "acct-1", LedgerAccountId: "ledger-1", DecisionId: "dec-1"}, nil
	})
	leader := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}
	led := make(chan string, 1)
	go func() {
		r, err := trySend(e.client(), leader.msg(), 5*time.Second)
		c, _ := replyCodes(r, err)
		led <- c
	}()
	eventually(t, "the leader to reach policy", func() bool { return len(e.policy.AuthorizeRequests()) == 1 })

	wrongKind := tap{lifecycle: lc(2), stan: stanOf(2), amount: 450, procCode: "200000"}
	zero := tap{lifecycle: lc(3), stan: stanOf(3)}
	for _, p := range []struct {
		tap  tap
		want string
	}{{wrongKind, "12"}, {zero, "13"}} {
		if c := code(e.send(e.client(), p.tap.msg())); c != p.want {
			t.Errorf("lifecycle %s behind a leader in policy: code %s, want %s at once", p.tap.lifecycle, c, p.want)
		}
	}
	close(release)
	if c := <-led; c != "00" {
		t.Errorf("leader code %s, want 00", c)
	}
}

func TestAuth_SameCardBurst_OneApprovalAtProductionBudgets(t *testing.T) {
	e := newEnv(t, 500, realOptions())

	counts := tally(e.sendAllTaps(e.client(), sameCardBurst(20)))

	if counts["00"] != 1 || counts["51"] != 19 {
		t.Fatalf("reply codes %v, want one 00 and nineteen 51", counts)
	}
	if e.ledger.Funds() != 0 {
		t.Errorf("funds left %d, want 0: the one approval holds them", e.ledger.Funds())
	}
	if got := len(e.policy.Releases()); got != 19 {
		t.Errorf("%d policy.Release calls, want 19", got)
	}
}

// Each instance has its own line, so their leaders reach the ledger together; the ledger's funds check (the fake's,
// standing in for the conditional update that is the authority, INV-4) refuses the second approval.
func TestAuth_SameCardTwoInstances_DatabaseRefusesSecondApproval(t *testing.T) {
	e := newEnv(t, 500, roomyOptions())
	e.ledger.SetDelay(10*time.Millisecond, false)
	other, err := New(e.db.AppPool(2), e.db.AppPool(2), clock.System(), e.policyClient, e.ledgerClient, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	otherSrv := iso8583.NewServer(other.Handle, func(err error) { t.Logf("other server: %v", err) })
	if err := otherSrv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(otherSrv.Close)
	otherClient, err := iso8583.Dial(context.Background(), otherSrv.Addr(), func(err error) { t.Logf("other client: %v", err) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherClient.Close() })

	taps := sameCardBurst(20)
	var got [2][]string
	var wg sync.WaitGroup
	for i, c := range []*iso8583.Client{e.client(), otherClient} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = e.sendAllTaps(c, taps[i*10:(i+1)*10])
		}()
	}
	wg.Wait()

	counts := tally(append(got[0], got[1]...))
	if counts["00"] != 1 || counts["51"] != 19 {
		t.Fatalf("reply codes %v (instance one %v, instance two %v), want one 00 and nineteen 51", counts, got[0], got[1])
	}
	if e.ledger.Funds() != 0 {
		t.Errorf("funds left %d, want 0: held once", e.ledger.Funds())
	}
	if a := len(e.outbox("card.authorized")); a != 1 {
		t.Errorf("%d card.authorized events, want 1", a)
	}
	if p := e.ledger.PeakPlaceHolds(); p < 2 {
		t.Errorf("at most %d PlaceHold calls at once, want 2: each instance's leader in the ledger together", p)
	}
}

func TestAuth_SameCardQueueFull_Replies91AndMarksVoid(t *testing.T) {
	opts := roomyOptions()
	opts.CardQueueDepth = 1
	e := newEnv(t, 1_000_000, opts)
	e.policy.SetDelay(300 * time.Millisecond)
	leader, follower := tap{lifecycle: lc(1), stan: stanOf(1), amount: 450}, tap{lifecycle: lc(2), stan: stanOf(2), amount: 450}

	led := make(chan string, 1)
	go func() {
		r, err := trySend(e.client(), leader.msg(), 5*time.Second)
		c, _ := replyCodes(r, err)
		led <- c
	}()
	eventually(t, "the leader to reach policy", func() bool { return len(e.policy.AuthorizeRequests()) == 1 })

	start := time.Now()
	reply := e.send(e.client(), follower.msg())

	if code(reply) != "91" {
		t.Fatalf("tap past a full line: code %s, want 91", code(reply))
	}
	if took := time.Since(start); took > 150*time.Millisecond {
		t.Errorf("the 91 took %v, want it at once, not after the leader", took)
	}
	if row := e.row(follower.key()); row.Status != statusVoidPending || deref(row.ResponseCode) != "91" {
		t.Errorf("row of the refused tap: %+v, want void_pending with 91", row)
	}
	if c := <-led; c != "00" {
		t.Errorf("leader code %s, want 00", c)
	}
	if got := len(e.policy.AuthorizeRequests()); got != 1 {
		t.Errorf("%d Authorize calls, want only the leader's", got)
	}
}
