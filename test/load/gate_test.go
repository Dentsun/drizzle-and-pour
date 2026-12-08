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
		"wrong plan":       {func(r *harness.LoadResult) { r.Planned, r.Sent, r.Approved = 600, 600, 600 }, "planned"},
		"wrong rate":       {func(r *harness.LoadResult) { r.RatePerSecond = 50 }, "rate"},
		"wrong duration":   {func(r *harness.LoadResult) { r.DurationSeconds = 150 }, "duration"},
		"approved short":   {func(r *harness.LoadResult) { r.Approved = 29999 }, "approved"},
	} {
		r := good()
		c.mutate(&r)
		got := Judge(r, Target)
		if len(got) == 0 || !strings.Contains(strings.Join(got, ";"), c.want) {
			t.Errorf("%s: failures %v, want one naming %q", name, got, c.want)
		}
	}
}

func TestJudge_ZeroResultFails(t *testing.T) {
	if got := Judge(harness.LoadResult{}, Target); len(got) == 0 {
		t.Error("an all-zero result passed, want failures: the gate must not pass vacuously")
	}
}

func TestJudge_ExactlyAtTheThresholdPasses(t *testing.T) {
	r := good()
	r.Latency.P50, r.Latency.P99 = 25, 100
	if got := Judge(r, Target); len(got) != 0 {
		t.Errorf("failures %v: at or under the threshold is a pass", got)
	}
}

// goodBurst is a same-card run that met BurstTarget: one approval, every other tap declined 51.
func goodBurst() harness.LoadResult {
	r := harness.LoadResult{RatePerSecond: 25, DurationSeconds: 2, Planned: 50, Sent: 50, Approved: 1, Declined: 49, MaxLagMs: 4, ElapsedMs: 2010,
		ResponseCodes: map[string]int{"00": 1, "51": 49}}
	r.Latency.P50, r.Latency.P99, r.Latency.Max = 6, 38, 41
	return r
}

func TestJudge_BurstPassesOneApprovalAndDeclines(t *testing.T) {
	if got := Judge(goodBurst(), BurstTarget); len(got) != 0 {
		t.Errorf("failures %v, want none", got)
	}
}

func TestJudge_BurstFailsOnNinetyOneOrSecondApproval(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(*harness.LoadResult)
		want   string
	}{
		"a 91": {func(r *harness.LoadResult) {
			r.ResponseCodes["51"], r.ResponseCodes["91"], r.Declined, r.Errors = 48, 1, 48, 1
		}, "91"},
		"a second approval": {func(r *harness.LoadResult) {
			r.ResponseCodes["00"], r.ResponseCodes["51"], r.Approved, r.Declined = 2, 48, 2, 48
		}, "approved 2"},
		"no approval": {func(r *harness.LoadResult) {
			r.ResponseCodes["00"], r.ResponseCodes["51"], r.Approved, r.Declined = 0, 50, 0, 50
		}, "approved 0"},
		"an empty reply": {func(r *harness.LoadResult) {
			r.ResponseCodes["51"], r.Declined, r.Errors = 48, 48, 1
		}, "no reply"},
		"a decline other than 51": {func(r *harness.LoadResult) {
			r.ResponseCodes["51"], r.ResponseCodes["05"] = 48, 1
			r.Declined = 49
		}, "51"},
		"p99 over the burst's threshold": {func(r *harness.LoadResult) { r.Latency.P99 = 100.5 }, "p99"},
		"short of the run":               {func(r *harness.LoadResult) { r.Sent, r.Declined, r.ResponseCodes["51"] = 40, 39, 39 }, "sent"},
		"generator behind":               {func(r *harness.LoadResult) { r.MaxLagMs = 2000 }, "behind"},
	} {
		r := goodBurst()
		c.mutate(&r)
		got := Judge(r, BurstTarget)
		if len(got) == 0 || !strings.Contains(strings.Join(got, ";"), c.want) {
			t.Errorf("%s: failures %v, want one naming %q", name, got, c.want)
		}
	}
}

func TestJudge_BurstZeroResultFails(t *testing.T) {
	if got := Judge(harness.LoadResult{}, BurstTarget); len(got) == 0 {
		t.Error("an all-zero result passed the burst rule, want failures: the gate must not pass vacuously")
	}
}

func TestBurstRequest_TapsOneCardForTheTargetsRun(t *testing.T) {
	card := harness.LoadCard{PAN: "9999420000000012", Expiry: "2912"}
	req := BurstRequest(card, 100)
	if len(req.Cards) != 1 || req.Cards[0] != card || req.AmountMinor != 100 ||
		req.RatePerSecond != BurstTarget.Rate || req.DurationSeconds != BurstTarget.Seconds {
		t.Errorf("request %+v, want one card tapped for 100 at the burst target's rate and duration", req)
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

func TestParseInvariants_ExponentFormCounter(t *testing.T) {
	inv, checked := ParseInvariants("ledger_invariant_ok 1\nledger_invariant_failures_total 1e+06\n")
	if !checked || inv.Failures != 1000000 {
		t.Errorf("got %+v checked %v, want 1000000 failures read from 1e+06", inv, checked)
	}
}

func TestParseInvariants_UnparsableCounterIsNotChecked(t *testing.T) {
	if _, checked := ParseInvariants("ledger_invariant_ok 1\nledger_invariant_failures_total NaNx\n"); checked {
		t.Error("checked with an unreadable counter, want false")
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
