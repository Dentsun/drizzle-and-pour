//go:build load

package load

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	coffeeShop = "SIMCOFFEE000001"
	tapMinor   = 100
	warmupTaps = 100 // a short run first, so connection set-up is not in the measured run
	// warmupAttempts: a connection's first call costs more than policy's 20 ms budget, so a cold tap can be answered 91;
	// the warm-up repeats until one run approves every tap. Each attempt spends warmupTaps of the cards' funds and limit.
	warmupAttempts = 3
	// rampSeconds: a run at the main rate right after the warm-up, not judged. The warm-up's 20 a second keeps one call in
	// flight, so the services' connection pools and gRPC streams are still sized for that; the main rate needs several at
	// once, and each new connection costs more than policy's 20 ms budget, which shows as a 91 in the main run's first seconds.
	rampSeconds = 3
	cardBuffer     = 10000
	dailyLimit     = 200000 // policy's default daily limit per card, in minor units
	resultsFile    = "results/latest.json"
)

var stack *harness.Stack

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := harness.Start(ctx)
	cancel()
	switch {
	case errors.Is(err, harness.ErrInfraDown) && os.Getenv("CI") == "":
		fmt.Println("load: skipped:", err)
		return 0
	case err != nil:
		fmt.Println("load:", err)
		return 1
	}
	stack = s
	defer s.Stop()
	code := m.Run()
	if code != 0 {
		s.Dump(os.Stderr)
	}
	return code
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			panic(key + " must be a positive integer")
		}
		return n
	}
	return def
}

// ledgerInvariants reads the ledger's own metrics, not Prometheus, so the gate does not depend on a scrape.
func ledgerInvariants(t *testing.T) (Invariants, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stack.LedgerMetricsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return ParseInvariants(string(body))
}

// pollUntil reports whether cond became true within d, so a miss goes into the report instead of ending the test.
func pollUntil(d time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(200 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

type report struct {
	Target Thresholds         `json:"target"`
	Cards  int                `json:"cards"`
	Result harness.LoadResult `json:"result"`
	// BurstTarget and Burst are the same-card run after the main one; its failures are in Failures, prefixed "burst: ".
	BurstTarget Thresholds         `json:"burst_target"`
	Burst       harness.LoadResult `json:"burst"`
	Invariants  struct {
		Before Invariants `json:"before"`
		After  Invariants `json:"after"`
	} `json:"invariants"`
	Failures []string `json:"failures"`
	Passed   bool     `json:"passed"`
}

func writeReport(t *testing.T, r report) {
	t.Helper()
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := resultsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("load report written to %s:\n%s", path, b)
}

func resultsPath() string {
	if v := os.Getenv("DRIZZLE_LOAD_RESULTS"); v != "" {
		return v
	}
	return resultsFile
}

// TestLoad_AuthorizationLatencyHoldsAtTarget runs the target load against the real services and fails on any miss: a
// latency threshold, an error, a decline, a generator that fell behind, or a broken ledger invariant. It then runs the
// same-card burst, which has its own rule and p99 (BurstTarget).
func TestLoad_AuthorizationLatencyHoldsAtTarget(t *testing.T) {
	th := Target
	th.Rate, th.Seconds = envInt("DRIZZLE_LOAD_RATE", th.Rate), envInt("DRIZZLE_LOAD_SECONDS", th.Seconds)
	nCards := envInt("DRIZZLE_LOAD_CARDS", 20)
	// A run that fails before the report is written must not leave an earlier run's report to be read as this one's.
	if err := os.Remove(resultsPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	// Separate customers: one account or one card would serialise every tap on one balance row and one limit row.
	perCard := (th.Rate*(th.Seconds+rampSeconds)+warmupTaps*warmupAttempts)/nCards + 1
	if perCard*tapMinor > dailyLimit {
		t.Fatalf("%d taps of %d on each of %d cards is over the %d daily limit: raise DRIZZLE_LOAD_CARDS", perCard, tapMinor, nCards, dailyLimit)
	}
	cards := make([]harness.LoadCard, nCards)
	for i := range cards {
		cust := stack.NewCustomer(t)
		c := stack.IssueCard(t, cust)
		stack.ProbeUntil(t, c, 450, coffeeShop, "51")
		stack.Fund(t, cust, int64(perCard*tapMinor+cardBuffer))
		cards[i] = harness.LoadCard{PAN: c.Number, Expiry: c.Expiry}
	}

	// The burst's card is funded for one tap only, so every other tap on it is declined 51.
	burstCust := stack.NewCustomer(t)
	burstCard := stack.IssueCard(t, burstCust)
	stack.ProbeUntil(t, burstCard, 450, coffeeShop, "51")
	stack.Fund(t, burstCust, tapMinor)

	before, checked := ledgerInvariants(t)
	if !checked {
		harness.Eventually(t, "the ledger's first invariant check", 2*harness.InvariantInterval, func() bool {
			before, checked = ledgerInvariants(t)
			return checked
		})
	}
	if !before.OK {
		t.Fatalf("the ledger's invariants were already broken before the run: %+v", before)
	}

	for attempt := 1; ; attempt++ {
		w := stack.RunLoad(t, harness.LoadRequest{Cards: cards, RatePerSecond: 20, DurationSeconds: warmupTaps / 20, AmountMinor: tapMinor})
		if w.Approved == w.Sent {
			break
		}
		if attempt == warmupAttempts {
			t.Fatalf("the warm-up approved %d of %d taps on each of %d attempts, so the cards are not ready: %+v", w.Approved, w.Sent, attempt, w)
		}
		t.Logf("warm-up attempt %d approved %d of %d taps (codes %v); trying again", attempt, w.Approved, w.Sent, w.ResponseCodes)
	}
	ramp := stack.RunLoad(t, harness.LoadRequest{Cards: cards, RatePerSecond: th.Rate, DurationSeconds: rampSeconds, AmountMinor: tapMinor})
	t.Logf("ramp: approved %d of %d taps (codes %v); not judged", ramp.Approved, ramp.Sent, ramp.ResponseCodes)
	res := stack.RunLoad(t, harness.LoadRequest{Cards: cards, RatePerSecond: th.Rate, DurationSeconds: th.Seconds, AmountMinor: tapMinor})

	// The burst runs after the main run, on warm connections, and before the invariant wait so that check covers it too.
	burst := stack.RunLoad(t, BurstRequest(harness.LoadCard{PAN: burstCard.Number, Expiry: burstCard.Expiry}, tapMinor))
	var burstFailures []string
	for _, f := range Judge(burst, BurstTarget) {
		burstFailures = append(burstFailures, "burst: "+f)
	}
	// A 91 can follow a placed hold, which the void loop releases; one hold is the approved tap's.
	holds := 0
	if !pollUntil(15*time.Second, func() bool { holds = len(stack.Holds(t, burstCust)); return holds == 1 }) {
		burstFailures = append(burstFailures, fmt.Sprintf("burst: %d holds on the card, want 1 (the approved tap's)", holds))
	}

	// Two intervals later a check has run that began after the last tap. The ledger exports no per-check success
	// counter to wait on, so a check that could not read the database shows only as a rise in check_errors_total.
	time.Sleep(2 * harness.InvariantInterval)
	after, readable := ledgerInvariants(t)
	if !readable {
		t.Fatal("the ledger's invariant metrics could not be read after the run")
	}

	rep := report{Target: th, Cards: nCards, Result: res, BurstTarget: BurstTarget, Burst: burst}
	rep.Invariants.Before, rep.Invariants.After = before, after
	rep.Failures = append(Judge(res, th), burstFailures...)
	if f := JudgeInvariants(before, after); f != "" {
		rep.Failures = append(rep.Failures, f)
	}
	rep.Passed = len(rep.Failures) == 0
	writeReport(t, rep)
	for _, f := range rep.Failures {
		t.Error(f)
	}
}
