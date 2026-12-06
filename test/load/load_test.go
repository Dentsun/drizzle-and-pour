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
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	coffeeShop  = "SIMCOFFEE000001"
	tapMinor    = 100
	warmupTaps  = 100 // a short run first, so connection set-up is not in the measured run
	cardBuffer  = 10000
	dailyLimit  = 200000 // policy's default daily limit per card, in minor units
	resultsFile = "results/latest.json"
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

type invariants struct {
	OK       bool `json:"ok"`
	Failures int  `json:"failures_total"`
}

// ledgerInvariants reads the ledger's own metrics, not Prometheus, so the gate does not depend on a scrape.
func ledgerInvariants(t *testing.T) (invariants, bool) {
	t.Helper()
	resp, err := http.Get(stack.LedgerMetricsURL) //nolint:noctx // a local metrics read in a test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var inv invariants
	checked := false
	for _, line := range strings.Split(string(body), "\n") {
		name, val, ok := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case ok && name == "ledger_invariant_ok":
			checked, inv.OK = true, val == "1"
		case ok && name == "ledger_invariant_failures_total":
			inv.Failures, _ = strconv.Atoi(val)
		}
	}
	return inv, checked
}

type report struct {
	Target     Thresholds         `json:"target"`
	Cards      int                `json:"cards"`
	Result     harness.LoadResult `json:"result"`
	Invariants struct {
		Before invariants `json:"before"`
		After  invariants `json:"after"`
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
	path := envOr("DRIZZLE_LOAD_RESULTS", resultsFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("load report written to %s:\n%s", path, b)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestLoad_AuthorizationLatencyHoldsAtTarget runs the target load against the real services and fails on any miss: a
// latency threshold, an error, a decline, a generator that fell behind, or a broken ledger invariant.
func TestLoad_AuthorizationLatencyHoldsAtTarget(t *testing.T) {
	th := Target
	th.Rate, th.Seconds = envInt("DRIZZLE_LOAD_RATE", th.Rate), envInt("DRIZZLE_LOAD_SECONDS", th.Seconds)
	nCards := envInt("DRIZZLE_LOAD_CARDS", 20)

	// Separate customers: one account or one card would serialise every tap on one balance row and one limit row.
	perCard := (th.Rate*th.Seconds+warmupTaps)/nCards + 1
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

	if w := stack.RunLoad(t, harness.LoadRequest{Cards: cards, RatePerSecond: 20, DurationSeconds: warmupTaps / 20, AmountMinor: tapMinor}); w.Errors != 0 {
		t.Fatalf("the warm-up run had %d errors: %+v", w.Errors, w)
	}
	res := stack.RunLoad(t, harness.LoadRequest{Cards: cards, RatePerSecond: th.Rate, DurationSeconds: th.Seconds, AmountMinor: tapMinor})

	// Two intervals later a check has run that began after the last tap.
	time.Sleep(2 * harness.InvariantInterval)
	after, _ := ledgerInvariants(t)

	rep := report{Target: th, Cards: nCards, Result: res}
	rep.Invariants.Before, rep.Invariants.After = before, after
	rep.Failures = Judge(res, th)
	if !after.OK || after.Failures != before.Failures {
		rep.Failures = append(rep.Failures, fmt.Sprintf("ledger invariants: %+v before the run, %+v after", before, after))
	}
	rep.Passed = len(rep.Failures) == 0
	writeReport(t, rep)
	for _, f := range rep.Failures {
		t.Error(f)
	}
}
