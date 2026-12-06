package load

import (
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

func good() harness.LoadResult {
	r := harness.LoadResult{RatePerSecond: 100, DurationSeconds: 300, Planned: 30000, Sent: 30000, Approved: 30000, MaxLagMs: 12, ElapsedMs: 300120}
	r.Latency.P50, r.Latency.P99, r.Latency.Max = 3.1, 9.4, 40
	return r
}

func TestJudge_PassesAGoodRun(t *testing.T) {
	if got := Judge(good(), Target); len(got) != 0 {
		t.Errorf("failures %v, want none", got)
	}
}

func TestJudge_FailsEachBreachedThreshold(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(*harness.LoadResult)
		want   string
	}{
		"p99 over 100 ms":  {func(r *harness.LoadResult) { r.Latency.P99 = 100.5 }, "p99"},
		"p50 over 25 ms":   {func(r *harness.LoadResult) { r.Latency.P50 = 25.1 }, "p50"},
		"an error":         {func(r *harness.LoadResult) { r.Errors, r.Approved = 1, r.Approved-1 }, "error"},
		"a decline":        {func(r *harness.LoadResult) { r.Declined, r.Approved = 1, r.Approved-1 }, "decline"},
		"short of the run": {func(r *harness.LoadResult) { r.Sent, r.Approved = 29000, 29000 }, "sent"},
		"generator behind": {func(r *harness.LoadResult) { r.MaxLagMs = 2000 }, "behind"},
		"run stretched":    {func(r *harness.LoadResult) { r.ElapsedMs = 302000 }, "took"},
	} {
		r := good()
		c.mutate(&r)
		got := Judge(r, Target)
		if len(got) == 0 || !strings.Contains(strings.Join(got, ";"), c.want) {
			t.Errorf("%s: failures %v, want one naming %q", name, got, c.want)
		}
	}
}

func TestJudge_ExactlyAtTheThresholdPasses(t *testing.T) {
	r := good()
	r.Latency.P50, r.Latency.P99 = 25, 100
	if got := Judge(r, Target); len(got) != 0 {
		t.Errorf("failures %v: at or under the threshold is a pass", got)
	}
}

const metricsBody = `# TYPE ledger_invariant_ok gauge
ledger_invariant_ok 1
ledger_invariant_failures_total 0
ledger_invariant_check_errors_total 2
`

func TestParseInvariants_ReadsTheThreeSeries(t *testing.T) {
	inv, checked := ParseInvariants(metricsBody)
	if !checked || !inv.OK || inv.Failures != 0 || inv.CheckErrors != 2 {
		t.Errorf("got %+v checked %v, want ok with 0 failures and 2 check errors", inv, checked)
	}
	if _, checked := ParseInvariants("ledger_invariant_failures_total 0"); checked {
		t.Error("checked with no ledger_invariant_ok series, want false")
	}
}

func TestJudgeInvariants(t *testing.T) {
	before := Invariants{OK: true}
	for name, c := range map[string]struct {
		after Invariants
		fail  bool
	}{
		"unchanged":              {Invariants{OK: true}, false},
		"broken":                 {Invariants{OK: false}, true},
		"a failure counted":      {Invariants{OK: true, Failures: 1}, true},
		"a check could not read": {Invariants{OK: true, CheckErrors: 1}, true},
	} {
		if got := JudgeInvariants(before, c.after); (got != "") != c.fail {
			t.Errorf("%s: %q, want failure=%v", name, got, c.fail)
		}
	}
}
