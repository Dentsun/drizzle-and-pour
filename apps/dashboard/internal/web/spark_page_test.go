package web_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

const sparkSVG = `<svg class="spark-svg" role="img" aria-label="Main balance over the last 14 days"`

var sparkLine = regexp.MustCompile(`<polyline class="spark-line" vector-effect="non-scaling-stroke" points="([^"]*)"`)

// sparkCalls are the account page's sparkline reads: the activity calls from local midnight 13 days back.
func (g *rig) sparkCalls() []string {
	var out []string
	for _, c := range g.activityCalls() {
		if strings.Contains(c, sparkFrom) {
			out = append(out, c)
		}
	}
	return out
}

func TestAccountPage_SparklineSitsInsideTheHero(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = accountActivity
	hero := heroOf(t, g.get("/account").Body.String())
	mustContain(t, hero, sparkSVG, `viewBox="0 0 280 48" preserveAspectRatio="none"`, `<polygon class="spark-area"`, "Last 14 days")
	m := sparkLine.FindStringSubmatch(hero)
	if m == nil || len(strings.Fields(m[1])) != 14 {
		t.Errorf("the sparkline is not one 14-point line: %v", m)
	}
	// The poll replaces #hero, so the line updates with it.
	frag := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	mustContain(t, heroOf(t, frag), sparkSVG)
	mustContain(t, frag, `hx-select-oob="#hero,`)
}

func TestAccountPage_SparklineReadsFourteenDaysOnce(t *testing.T) {
	g := newRig(t)
	g.forgetCalls()
	g.get("/account")
	if calls := g.sparkCalls(); len(calls) != 1 || strings.Contains(calls[0], "cursor=") {
		t.Errorf("sparkline calls %v, want one from=2026-11-23 with no cursor", calls)
	}
	if calls := g.rangeCalls(); len(calls) != 1 {
		t.Errorf("range calls %v, want the range's own call beside the sparkline's", calls)
	}
}

func TestAccountPage_SparklineOmittedWhenFourteenDaysOverflowOnePage(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[],"transactions":[{"id":"t1","type":"capture","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T10:00:00Z"}],"next_cursor":"p2"}`
	g.fake.activity["p2"] = `{"holds":[],"transactions":[]}`
	g.forgetCalls()
	body := g.get("/account").Body.String()
	if strings.Contains(heroOf(t, body), `<svg`) {
		t.Error("a line drawn from part of 14 days of postings would be wrong: no sparkline")
	}
	for _, c := range g.activityCalls() {
		if strings.Contains(c, "cursor=") {
			t.Errorf("the page read a second page (%s)", c)
		}
	}
	mustContain(t, heroOf(t, body), `id="strip-total"`)
	mustContain(t, body, "Recent activity", "Showing 1 of the newest 200 in this range")
}

func TestAccountPage_SparklineReadFailureKeepsThePage(t *testing.T) {
	g := newRig(t)
	g.fake.activityFailFrom = "2026-11-23"
	rec := g.get("/account")
	if rec.Code != http.StatusOK {
		t.Fatalf("page %d, want 200 without the sparkline", rec.Code)
	}
	body := rec.Body.String()
	hero := heroOf(t, body)
	mustContain(t, hero, `id="strip-total"`, `id="strip-pending"`)
	if strings.Contains(hero, `<svg`) {
		t.Error("a failed sparkline read draws no line")
	}
	mustContain(t, body, "Recent activity")
}
