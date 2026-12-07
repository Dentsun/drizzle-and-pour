package cli

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday/closedaytest"
)

func TestCloseDay_CutsThenClosesEachDayAndWaitsUntilSettledOrReceivable(t *testing.T) {
	e := newEnv(t)
	e.days = []string{"2026-12-06", "2026-12-07"}
	e.pour = &closedaytest.Pour{Statuses: map[string][]string{"2026-12-06": {"running", "computed", "settling", "settled"}, "2026-12-07": {"receivable"}}}
	if code := e.run("close-day", "--days", "2"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := strings.Join(e.pour.Closed, ","); got != "2026-12-06,2026-12-07" {
		t.Errorf("pour closed %s, want the two dates in order", got)
	}
	for _, want := range []string{"business_date 2026-12-06 status settled records 2 net 527\n", "business_date 2026-12-07 status receivable records 2 net 527\n"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("output %q lacks %q", e.out.String(), want)
		}
	}
	calls := e.calls("POST", "/v1/days/close")
	if len(calls) == 2 && (calls[0].body["business_date"] != nil || calls[1].body["business_date"] != "2026-12-07") {
		t.Errorf("close bodies %v and %v, want the first open and the second naming the day after the first cut", calls[0].body, calls[1].body)
	}
	if len(calls) != 2 || calls[0].idem == "" || calls[0].idem == calls[1].idem {
		t.Errorf("%d close calls with keys %q and %q, want two with different keys", len(calls), calls[0].idem, calls[len(calls)-1].idem)
	}
	if e.pourDialed != defaultPourTarget {
		t.Errorf("dialed %q, want the default %q", e.pourDialed, defaultPourTarget)
	}
}

func TestCloseDay_DefaultsToOneDayAndReadsThePourTarget(t *testing.T) {
	e := newEnv(t)
	e.vars["DRIZZLE_POUR_TARGET"] = "pour.example.test:9121"
	e.days = []string{"2026-12-06", "2026-12-07"}
	e.pour = &closedaytest.Pour{}
	if code := e.run("close-day"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if len(e.pour.Closed) != 1 || e.pourDialed != "pour.example.test:9121" {
		t.Errorf("closed %v via %q, want one day via the env target", e.pour.Closed, e.pourDialed)
	}
}

// A blocked day ends the run with exit 1 and says why: the line gains the block reason, and stderr points at the
// exceptions.
func TestCloseDay_BlockedPrintsReason(t *testing.T) {
	e := newEnv(t)
	e.days = []string{"2026-12-06", "2026-12-07"}
	e.pour = &closedaytest.Pour{Statuses: map[string][]string{"2026-12-06": {"running", "computed", "blocked"}}, BlockReason: "liquidity_shortfall"}
	if code := e.run("close-day", "--days", "2"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if want := "business_date 2026-12-06 status blocked records 2 net 527 block_reason liquidity_shortfall\n"; !strings.Contains(e.out.String(), want) {
		t.Errorf("stdout %q, want %q", e.out.String(), want)
	}
	if !strings.Contains(e.err.String(), "liquidity_shortfall") || !strings.Contains(e.err.String(), "exceptions --date 2026-12-06") {
		t.Errorf("stderr %q, want the reason and where to look", e.err.String())
	}
	if len(e.pour.Closed) != 1 {
		t.Errorf("pour closed %v, want the run to stop after the blocked day", e.pour.Closed)
	}
}

func TestCloseDay_RefusesBadDaysBeforeAnyCall(t *testing.T) {
	for _, days := range []string{"0", "-1", "32", "x"} {
		e := newEnv(t)
		e.pour = &closedaytest.Pour{}
		if code := e.run("close-day", "--days", days); code != 2 {
			t.Errorf("--days %s: exit %d, want 2", days, code)
		}
		if len(e.calls("POST", "/v1/days/close")) != 0 || e.pourDialed != "" {
			t.Errorf("--days %s: something was called", days)
		}
	}
}

func TestCloseDay_NetworkSimRefusalIsShownAndPourIsNotCalled(t *testing.T) {
	e := newEnv(t)
	e.pour = &closedaytest.Pour{}
	if code := e.run("close-day"); code != 1 || !strings.Contains(e.err.String(), "date_not_open") {
		t.Errorf("exit %d stderr %q, want 1 and the code", code, e.err.String())
	}
	if len(e.pour.Closed) != 0 {
		t.Errorf("pour closed %v after network-sim refused", e.pour.Closed)
	}
}

func TestCloseDay_UnreachablePourIsFoundBeforeAnythingIsCut(t *testing.T) {
	e := newEnv(t)
	e.days = []string{"2026-12-06"}
	e.pour = &closedaytest.Pour{GetErr: status.Error(codes.Unavailable, "connection refused")}
	if code := e.run("close-day"); code != 1 || !strings.Contains(e.err.String(), "nothing was cut") {
		t.Errorf("exit %d stderr %q, want 1 saying nothing was cut", code, e.err.String())
	}
	if n := len(e.calls("POST", "/v1/days/close")); n != 0 {
		t.Errorf("%d cuts after an unreachable pour, want none", n)
	}
}

func TestCloseDay_PourDownIsReported(t *testing.T) {
	e := newEnv(t)
	e.days = []string{"2026-12-06"}
	e.pour = &closedaytest.Pour{CloseErr: status.Error(codes.Unavailable, "temporal is down")}
	if code := e.run("close-day"); code != 1 || !strings.Contains(e.err.String(), "2026-12-06") {
		t.Errorf("exit %d stderr %q, want 1 naming the date", code, e.err.String())
	}
}

func TestCapture_SendsCentsAndTheFinalFlag(t *testing.T) {
	e := newEnv(t)
	if code := e.run("capture", "--lifecycle", "000000000000001", "--amount", "5.40", "--final=false"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	calls := e.calls("POST", "/v1/captures")
	if len(calls) != 1 || calls[0].idem == "" {
		t.Fatalf("%d capture calls, want one with a key", len(calls))
	}
	b := calls[0].body
	if b["lifecycle_id"] != "000000000000001" || b["amount_minor"] != float64(540) || b["final"] != false {
		t.Errorf("body %v, want the lifecycle, 540 cents and final false", b)
	}
	if !strings.Contains(e.out.String(), "capture_id cap-1") || !strings.Contains(e.out.String(), "business_date 2026-12-06") {
		t.Errorf("output %q", e.out.String())
	}
}

func TestCapture_DefaultsToFinalAndRefusesBadAmounts(t *testing.T) {
	e := newEnv(t)
	if code := e.run("capture", "--lifecycle", "000000000000001", "--amount", "1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if b := e.calls("POST", "/v1/captures")[0].body; b["final"] != true {
		t.Errorf("final %v, want true by default", b["final"])
	}
	for _, amount := range []string{"1.005", "0", "-1", ""} {
		if code := e.run("capture", "--lifecycle", "000000000000001", "--amount", amount); code != 2 {
			t.Errorf("--amount %q: exit %d, want 2", amount, code)
		}
	}
	if n := len(e.calls("POST", "/v1/captures")); n != 1 {
		t.Errorf("%d capture calls, want only the first", n)
	}
}
