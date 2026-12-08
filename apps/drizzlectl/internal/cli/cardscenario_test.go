package cli

import (
	"strings"
	"sync"
	"testing"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday/closedaytest"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

// cardEnv is a fake stack for one card scenario: the probe answers 51, every later tap 00; accounts-api answers the
// balances (posted, held) and hold lists in turn, the last one repeating; network-sim cuts the given days.
func cardEnv(t *testing.T, days []string, balances [][2]int64, holds [][]map[string]any) *env {
	t.Helper()
	e := newEnv(t)
	var mu sync.Mutex
	taps := 0
	e.answerFor = func(string) string {
		mu.Lock()
		defer mu.Unlock()
		if taps++; taps == 1 {
			return "51" // the probe: policy knows the unfunded card
		}
		return "00"
	}
	e.days, e.balances, e.holds = days, balances, holds
	e.pour = &closedaytest.Pour{}
	return e
}

func hold(lifecycle string, minor int64) map[string]any {
	return map[string]any{"lifecycle_id": lifecycle, "held_minor": minor}
}

const lifecycle = "000000000000001" // what the fake network-sim gives every tap

func (e *env) mustPass(name string) {
	e.t.Helper()
	if code := e.run("scenario", name); code != 0 {
		e.t.Fatalf("exit %d: %s", code, e.err.String())
	}
	e.mustNotShow("scenario "+name, e.session, e.password)
}

func TestScenarioCLI_Tip_PostsTheClearedAmount(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06"}, [][2]int64{{10000, 450}, {9460, 0}}, [][]map[string]any{{}})
	e.mustPass("tip")
	if f := e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor(); f != 10000 {
		t.Errorf("funded %d, want 10000", f)
	}
	taps := e.calls("POST", "/v1/authorizations")
	if len(taps) != 2 || taps[1].body["amount_minor"] != float64(450) {
		t.Fatalf("authorizations %+v, want the probe and one tap of 450", taps)
	}
	caps := e.calls("POST", "/v1/captures")
	if len(caps) != 1 || caps[0].body["amount_minor"] != float64(540) || caps[0].body["final"] != true || caps[0].body["lifecycle_id"] != lifecycle || caps[0].idem == "" {
		t.Errorf("captures %+v, want one final capture of 540 on the tap's lifecycle", caps)
	}
	if len(e.pour.Closed) != 1 || !strings.Contains(e.out.String(), "business_date 2026-12-06 status settled") {
		t.Errorf("pour closed %v, output %q; want one closed day printed", e.pour.Closed, e.out.String())
	}
}

func TestScenarioCLI_Tip_FailsWhenTheTipIsNotPosted(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06"}, [][2]int64{{10000, 450}, {9550, 0}}, [][]map[string]any{{}})
	if code := e.run("scenario", "tip"); code != 1 || !strings.Contains(e.err.String(), "9460") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the posted balance it expected", code, e.err.String())
	}
}

func TestScenarioCLI_Tip_FailsWhenTheTapIsDeclined(t *testing.T) {
	e := cardEnv(t, nil, nil, nil)
	e.answerFor = func(string) string { return "51" }
	e.probeCode = "51"
	if code := e.run("scenario", "tip"); code != 1 || !strings.Contains(e.err.String(), `"51"`) {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the 51", code, e.err.String())
	}
	if len(e.calls("POST", "/v1/captures")) != 0 || len(e.pour.Closed) != 0 {
		t.Error("a declined tap was captured or a day was closed")
	}
}

// fakeCardAuth answers every 0100 with 00 and keeps the fields the incremental test reads.
func fakeCardAuth(t *testing.T) (addr string, got func() map[int]string) {
	t.Helper()
	var mu sync.Mutex
	var seen map[int]string
	srv := iso8583.NewServer(func(req *moov.Message) *moov.Message {
		mu.Lock()
		seen = map[int]string{}
		for _, de := range []int{2, 4, 11, 18, 42, 48, 62} {
			seen[de], _ = req.GetString(de)
		}
		mu.Unlock()
		rep, err := iso8583.NewReply(req, "00")
		if err != nil {
			t.Error(err)
		}
		return rep
	}, nil)
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv.Addr(), func() map[int]string { mu.Lock(); defer mu.Unlock(); return seen }
}

func TestScenarioCLI_Incremental_SendsTheIncrementToCardAuth(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06"}, [][2]int64{{20000, 15000}, {5800, 0}}, [][]map[string]any{{hold(lifecycle, 15000)}, {}})
	addr, got := fakeCardAuth(t)
	e.vars["DRIZZLE_CARD_AUTH_TARGET"] = addr
	e.mustPass("incremental")
	if f := e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor(); f != 20000 {
		t.Errorf("funded %d, want 20000", f)
	}
	inc := got()
	if inc[48] != "INC" || strings.TrimLeft(inc[4], "0") != "5000" || inc[62] != lifecycle || inc[18] != "5814" {
		t.Errorf("increment fields %v, want DE48 INC for 5000 on the tap's lifecycle at MCC 5814", inc)
	}
	caps := e.calls("POST", "/v1/captures")
	if len(caps) != 1 || caps[0].body["amount_minor"] != float64(14200) || caps[0].body["final"] != true {
		t.Errorf("captures %+v, want one final capture of 14200", caps)
	}
}

func TestScenarioCLI_Incremental_FailsWhenCardAuthIsUnreachable(t *testing.T) {
	e := cardEnv(t, nil, nil, nil)
	e.vars["DRIZZLE_CARD_AUTH_TARGET"] = "127.0.0.1:1"
	if code := e.run("scenario", "incremental"); code != 1 || !strings.Contains(e.err.String(), "card-auth") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming card-auth", code, e.err.String())
	}
	if len(e.calls("POST", "/v1/captures")) != 0 {
		t.Error("captured although the increment was never answered")
	}
}

func TestScenarioCLI_SplitShipment_ClearsTwoShipmentsOnTwoDays(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06", "2026-12-07"}, [][2]int64{{7500, 3500}, {4000, 0}}, [][]map[string]any{{hold(lifecycle, 3500)}, {}})
	e.mustPass("split-shipment")
	caps := e.calls("POST", "/v1/captures")
	if len(caps) != 2 || caps[0].body["amount_minor"] != float64(2500) || caps[0].body["final"] != false ||
		caps[1].body["amount_minor"] != float64(3500) || caps[1].body["final"] != true {
		t.Errorf("captures %+v, want 2500 not final, then 3500 final", caps)
	}
	if len(e.pour.Closed) != 2 {
		t.Errorf("pour closed %v, want two days", e.pour.Closed)
	}
}

func TestScenarioCLI_ForcePost_PostsAPurchaseNobodyAuthorized(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06"}, [][2]int64{{8800, 0}}, [][]map[string]any{{}})
	e.mustPass("force-post")
	if n := len(e.calls("POST", "/v1/authorizations")); n != 1 {
		t.Errorf("%d authorizations, want only the probe", n)
	}
	fp := e.calls("POST", "/v1/force-posts")
	if len(fp) != 1 || fp[0].body["amount_minor"] != float64(1200) || fp[0].body["pan"] != "4000000000000001" || fp[0].body["mcc"] != "5814" || fp[0].idem == "" {
		t.Errorf("force posts %+v, want one of 1200 for the card at MCC 5814", fp)
	}
	if !strings.Contains(e.out.String(), "lifecycle_id fp-lifecycle") {
		t.Errorf("output %q, want the force post's lifecycle", e.out.String())
	}
}

func TestScenarioCLI_HoldExpiry_ReleasesTheHoldAtTheEighthClose(t *testing.T) {
	days := []string{"2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04", "2026-12-05", "2026-12-06", "2026-12-07", "2026-12-08"}
	e := cardEnv(t, days, [][2]int64{{10000, 2000}, {10000, 2000}, {10000, 0}}, [][]map[string]any{{hold(lifecycle, 2000)}, {}})
	e.mustPass("hold-expiry")
	if len(e.pour.Closed) != 8 {
		t.Errorf("pour closed %d days, want 8", len(e.pour.Closed))
	}
	if len(e.calls("POST", "/v1/captures")) != 0 {
		t.Error("the hold was captured, want it left to expire")
	}
}

func TestScenarioCLI_HoldExpiry_FailsWhenTheHoldGoesEarly(t *testing.T) {
	days := []string{"2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04", "2026-12-05", "2026-12-06", "2026-12-07", "2026-12-08"}
	e := cardEnv(t, days, [][2]int64{{10000, 2000}, {10000, 0}}, [][]map[string]any{{}})
	if code := e.run("scenario", "hold-expiry"); code != 1 || len(e.pour.Closed) != 7 {
		t.Errorf("exit %d after %d closes; want exit 1 after the seventh", code, len(e.pour.Closed))
	}
}

func TestScenarioCLI_Refund_TakesBackUnderTheRuleTableAndPutsTheModeBack(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06", "2026-12-07"}, [][2]int64{{9460, 0}, {10000, 0}}, [][]map[string]any{{}})
	e.interchange = "flat"
	e.nets = map[string]int64{"2026-12-06": 528, "2026-12-07": -528}
	e.pour.Nets = e.nets
	e.mustPass("refund")
	modes := e.calls("PUT", "/v1/interchange")
	if len(modes) != 2 || modes[0].body["mode"] != "rules" || modes[1].body["mode"] != "flat" {
		t.Errorf("interchange puts %+v, want rules, then the flat mode it found", modes)
	}
	refunds := e.calls("POST", "/v1/refunds")
	if len(refunds) != 1 || refunds[0].body["amount_minor"] != float64(540) || refunds[0].body["lifecycle_id"] != lifecycle {
		t.Errorf("refunds %+v, want one of 540 on the tap's lifecycle", refunds)
	}
}

func TestScenarioCLI_Refund_FailsOnAWrongNetAndStillPutsTheModeBack(t *testing.T) {
	e := cardEnv(t, []string{"2026-12-06", "2026-12-07"}, [][2]int64{{9460, 0}, {10000, 0}}, [][]map[string]any{{}})
	e.interchange = "off"
	e.nets = map[string]int64{"2026-12-06": 540, "2026-12-07": -540} // interchange did not apply
	e.pour.Nets = e.nets
	if code := e.run("scenario", "refund"); code != 1 || !strings.Contains(e.err.String(), "528") {
		t.Errorf("exit %d, stderr %q; want exit 1 naming the net of 528", code, e.err.String())
	}
	if modes := e.calls("PUT", "/v1/interchange"); len(modes) != 2 || modes[1].body["mode"] != "off" {
		t.Errorf("interchange puts %+v, want the mode put back to off", modes)
	}
}
