// Package load holds the load run's pass or fail rule. The run itself is load_test.go, behind the load build tag,
// because it needs the Compose stack.
package load

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// Thresholds are what a run must meet. Latency is measured by network-sim from sending the 0100 to reading the 0110,
// which includes the loopback hop and so is never below card-auth's own request-to-reply time (ADR 0049).
type Thresholds struct {
	Rate              int     `json:"rate_per_second"`
	Seconds           int     `json:"duration_seconds"`
	P50Ms             float64 `json:"p50_ms_max"`
	P99Ms             float64 `json:"p99_ms_max"`
	MaxGeneratorLagMs int64   `json:"max_generator_lag_ms"`
	// Burst marks the same-card run: every tap is on one card funded for one, so Judge wants one approval and a 51 for
	// each other tap, and gates no p50.
	Burst bool `json:"burst,omitempty"`
}

// Target is the authorization path's target: 100 taps a second for 5 minutes, p99 at or under 100 ms, p50 at or under 25 ms.
var Target = Thresholds{Rate: 100, Seconds: 300, P50Ms: 25, P99Ms: 100, MaxGeneratorLagMs: 1000}

// BurstTarget is the same-card run: 50 taps on one card, 25 a second for 2 seconds, with funds for one; p99 at or under
// 100 ms. The taps are paced because card-auth serves a card one tap at a time, so a simultaneous burst runs the tail of
// its line out of the 80 ms deadline and answers 91 (ADR 0119, which the race test at the production budgets allows).
// The gap of 40 ms is a few times a tap's turn, so the line stays short and no tap should wait out its deadline. With 50
// taps the nearest-rank p99 is the slowest tap, so the threshold is a ceiling for every tap.
var BurstTarget = Thresholds{Rate: 25, Seconds: 2, P99Ms: 100, MaxGeneratorLagMs: 1000, Burst: true}

// Judge lists every way the run missed the thresholds; empty means it passed. In the main run any error or decline is a
// failure: the cards are funded and inside their limits, so every tap must be approved. The burst has its own rule, in
// judgeBurstReplies.
func Judge(r harness.LoadResult, th Thresholds) []string {
	var out []string
	if want := th.Rate * th.Seconds; r.Planned != want {
		out = append(out, fmt.Sprintf("planned %d taps, the target is %d", r.Planned, want))
	}
	if r.RatePerSecond != th.Rate {
		out = append(out, fmt.Sprintf("ran at rate %d a second, the target is %d", r.RatePerSecond, th.Rate))
	}
	if r.DurationSeconds != th.Seconds {
		out = append(out, fmt.Sprintf("ran for a duration of %d s, the target is %d s", r.DurationSeconds, th.Seconds))
	}
	if r.Sent != r.Planned {
		out = append(out, fmt.Sprintf("sent %d of %d planned taps", r.Sent, r.Planned))
	}
	if r.MaxLagMs > th.MaxGeneratorLagMs {
		out = append(out, fmt.Sprintf("the generator fell %d ms behind its schedule (limit %d ms), so the offered rate was not held", r.MaxLagMs, th.MaxGeneratorLagMs))
	}
	if r.ElapsedMs > int64(r.DurationSeconds)*1000+th.MaxGeneratorLagMs {
		out = append(out, fmt.Sprintf("the run took %d ms for a %d s schedule (slack %d ms), so taps went out late", r.ElapsedMs, r.DurationSeconds, th.MaxGeneratorLagMs))
	}
	if th.Burst {
		out = append(out, judgeBurstReplies(r)...)
	} else {
		if r.Approved != r.Sent {
			out = append(out, fmt.Sprintf("approved %d of %d sent taps", r.Approved, r.Sent))
		}
		if r.Errors != 0 {
			out = append(out, fmt.Sprintf("%d errors (no reply or code 91)", r.Errors))
		}
		if r.Declined != 0 {
			out = append(out, fmt.Sprintf("%d declines %v", r.Declined, r.ResponseCodes))
		}
		if r.Latency.P50 > th.P50Ms {
			out = append(out, fmt.Sprintf("p50 %.1f ms is over %.0f ms", r.Latency.P50, th.P50Ms))
		}
	}
	if r.Latency.P99 > th.P99Ms {
		out = append(out, fmt.Sprintf("p99 %.1f ms is over %.0f ms", r.Latency.P99, th.P99Ms))
	}
	return out
}

// judgeBurstReplies is the burst's rule on the codes: the card holds funds for one tap, so exactly one is approved
// (INV-4) and every other is declined 51. A 91 means a tap ran out of deadline in card-auth's line, and a tap with no
// reply has no code at all, so each gets its own message.
func judgeBurstReplies(r harness.LoadResult) []string {
	var out []string
	if r.Approved != 1 {
		out = append(out, fmt.Sprintf("approved %d taps, want exactly 1", r.Approved))
	}
	if n := r.ResponseCodes["91"]; n != 0 {
		out = append(out, fmt.Sprintf("%d taps answered 91, so they ran out of deadline in line", n))
	}
	if n := r.Errors - r.ResponseCodes["91"]; n != 0 {
		out = append(out, fmt.Sprintf("%d taps got no reply", n))
	}
	if want := r.Sent - 1; r.ResponseCodes["51"] != want {
		out = append(out, fmt.Sprintf("%d of the other %d taps were declined 51, want all of them (codes %v)", r.ResponseCodes["51"], want, r.ResponseCodes))
	}
	return out
}

// Invariants is what the ledger's metrics say about its invariant checks.
type Invariants struct {
	OK          bool `json:"ok"`
	Failures    int  `json:"failures_total"`
	CheckErrors int  `json:"check_errors_total"`
}

// ParseInvariants reads the ledger's metrics text. checked is false until the ledger has run its first check, and
// when a counter cannot be read: a misread counter would hide a rise.
func ParseInvariants(metrics string) (inv Invariants, checked bool) {
	unreadable := false
	for _, line := range strings.Split(metrics, "\n") {
		name, val, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		switch name {
		case "ledger_invariant_ok":
			checked, inv.OK = true, val == "1"
		case "ledger_invariant_failures_total":
			f, err := strconv.ParseFloat(val, 64)
			inv.Failures, unreadable = int(f), unreadable || err != nil
		case "ledger_invariant_check_errors_total":
			f, err := strconv.ParseFloat(val, 64)
			inv.CheckErrors, unreadable = int(f), unreadable || err != nil
		}
	}
	return inv, checked && !unreadable
}

// JudgeInvariants returns why the ledger's invariants cannot be called intact after the run, or "". A check that could
// not read the database leaves ledger_invariant_ok as it was, so a rise in the error count means the 1 may be stale.
func JudgeInvariants(before, after Invariants) string {
	if !after.OK || after.Failures != before.Failures || after.CheckErrors != before.CheckErrors {
		return fmt.Sprintf("ledger invariants: %+v before the run, %+v after", before, after)
	}
	return ""
}
