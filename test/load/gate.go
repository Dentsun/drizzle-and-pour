// Package load holds the load run's pass or fail rule. The run itself is load_test.go, behind the load build tag,
// because it needs the Compose stack.
package load

import (
	"fmt"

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
}

// Target is the authorization path's target: 100 taps a second for 5 minutes, p99 at or under 100 ms, p50 at or under 25 ms.
var Target = Thresholds{Rate: 100, Seconds: 300, P50Ms: 25, P99Ms: 100, MaxGeneratorLagMs: 1000}

// Judge lists every way the run missed the thresholds; empty means it passed. Any error or decline is a failure: the
// cards are funded and inside their limits, so every tap must be approved.
func Judge(r harness.LoadResult, th Thresholds) []string {
	var out []string
	if r.Sent != r.Planned {
		out = append(out, fmt.Sprintf("sent %d of %d planned taps", r.Sent, r.Planned))
	}
	if r.MaxLagMs > th.MaxGeneratorLagMs {
		out = append(out, fmt.Sprintf("the generator fell %d ms behind its schedule (limit %d ms), so the offered rate was not held", r.MaxLagMs, th.MaxGeneratorLagMs))
	}
	if r.Errors != 0 {
		out = append(out, fmt.Sprintf("%d errors (no reply or code 91)", r.Errors))
	}
	if r.Declined != 0 {
		out = append(out, fmt.Sprintf("%d declines %v", r.Declined, r.ResponseCodes))
	}
	if r.Latency.P99 > th.P99Ms {
		out = append(out, fmt.Sprintf("p99 %.1f ms is over %.0f ms", r.Latency.P99, th.P99Ms))
	}
	if r.Latency.P50 > th.P50Ms {
		out = append(out, fmt.Sprintf("p50 %.1f ms is over %.0f ms", r.Latency.P50, th.P50Ms))
	}
	return out
}
