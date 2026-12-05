package invariantjob

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func scrape(m *metrics) string {
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func TestMetrics_GaugeIsAbsentUntilTheFirstCheck(t *testing.T) {
	out := scrape(&metrics{})
	if strings.Contains(out, "\nledger_invariant_ok ") {
		t.Fatalf("the gauge has a value before any check ran:\n%s", out)
	}
	if !strings.Contains(out, "ledger_invariant_failures_total 0") || !strings.Contains(out, "ledger_invariant_check_errors_total 0") {
		t.Fatalf("counters should start at 0:\n%s", out)
	}
}

func TestMetrics_GaugeFollowsTheLastCheck(t *testing.T) {
	var m metrics
	m.observe(true)
	if out := scrape(&m); !strings.Contains(out, "ledger_invariant_ok 1\n") {
		t.Fatalf("after an intact check:\n%s", out)
	}
	m.observe(false)
	m.observe(false)
	out := scrape(&m)
	if !strings.Contains(out, "ledger_invariant_ok 0\n") || !strings.Contains(out, "ledger_invariant_failures_total 2\n") {
		t.Fatalf("after two broken checks:\n%s", out)
	}
	m.observe(true)
	if out := scrape(&m); !strings.Contains(out, "ledger_invariant_ok 1\n") || !strings.Contains(out, "ledger_invariant_failures_total 2\n") {
		t.Fatalf("recovery sets the gauge back and keeps the count:\n%s", out)
	}
}

func TestMetrics_AFailedReadLeavesTheGaugeAlone(t *testing.T) {
	var m metrics
	m.observe(true)
	m.readFailed()
	out := scrape(&m)
	if !strings.Contains(out, "ledger_invariant_ok 1\n") || !strings.Contains(out, "ledger_invariant_check_errors_total 1\n") {
		t.Fatalf("a check that could not read says nothing about the invariants:\n%s", out)
	}
}
