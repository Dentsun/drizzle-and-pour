package web_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// getIn is GET path from a browser whose tz cookie is zone.
func (g *rig) getIn(path, zone string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(sessionFor(g.fake.bearer))
	req.AddCookie(&http.Cookie{Name: "tz", Value: zone}) //nolint:gosec // G124: a request cookie
	rec := httptest.NewRecorder()
	g.web.ServeHTTP(rec, req)
	return rec
}

// The clock is 2026-12-06 18:00 UTC, which is already Monday 03:00 in Tokyo and still Sunday 10:00 in Los Angeles.
const zoneActivity = `{"holds":[
	{"id":"h1","lifecycle_id":"LC-1","held_minor":450,"expires_at":"2026-12-12T18:00:00Z","created_at":"2026-12-06T16:00:00Z","merchant_name":"LATE HOLD"},
	{"id":"h2","lifecycle_id":"LC-2","held_minor":100,"expires_at":"2026-12-12T18:00:00Z","created_at":"2026-12-06T10:00:00Z","merchant_name":"EARLY HOLD"}],
	"transactions":[
	{"id":"t1","type":"adjustment","business_date":"2026-12-06","amount_minor":100,"created_at":"2026-12-06T16:49:00Z"},
	{"id":"t2","type":"adjustment","business_date":"2026-12-06","amount_minor":200,"created_at":"2026-12-06T04:00:00Z"},
	{"id":"t3","type":"adjustment","business_date":"2026-12-04","amount_minor":300,"created_at":"2026-12-04T23:30:00Z"}]}`

func TestZone_TimesAndDayLabelsFollowTheViewersZone(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = zoneActivity

	// UTC: 16:49 and 10:00 are today, 04:00 today too.
	utc := g.get("/transactions").Body.String()
	mustContain(t, utc, "Today, 16:49", "Today, 04:00", "Dec 4, 23:30", "Times in UTC.")

	// Tokyo is nine hours ahead, so the same instants fall across midnight: 16:49Z is 01:49 today, 04:00Z is 13:00 yesterday,
	// 10:00Z is 19:00 yesterday and 23:30Z on the 4th is 08:30 on the 5th.
	tokyo := g.getIn("/transactions", "Asia/Tokyo").Body.String()
	mustContain(t, tokyo, "Today, 01:49", "Yesterday, 13:00", "Yesterday, 19:00 · Expires", "Dec 5, 08:30", "Times in Asia/Tokyo.")
	if strings.Contains(tokyo, "Times in UTC") {
		t.Error("the caption must name the viewer's zone")
	}

	// Los Angeles is eight hours behind: 04:00Z is 20:00 yesterday, 16:49Z is 08:49 today.
	la := g.getIn("/transactions", "America/Los_Angeles").Body.String()
	mustContain(t, la, "Today, 08:49", "Yesterday, 20:00", "Dec 4, 15:30", "Times in America/Los_Angeles.")
}

func TestZone_AccountRangeStartsAtTheViewersMidnight(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = zoneActivity
	body := g.getIn("/account?range=today", "Asia/Tokyo").Body.String()
	// Midnight in Tokyo is 15:00 UTC the day before, so a hold made at 10:00 UTC is not today's and one at 16:00 UTC is.
	mustContain(t, body, "LATE HOLD", "Today, 01:00", "Today, 01:49", "Showing 2 of 2", "Times in Asia/Tokyo.")
	if strings.Contains(body, "EARLY HOLD") {
		t.Error("a hold made before the viewer's midnight is not in the Today range")
	}
	// accounts-api returns the whole UTC day 2026-12-06, including a posting made at 13:00 yesterday in Tokyo.
	if strings.Contains(body, "Yesterday, 13:00") {
		t.Error("a posting made before the viewer's midnight is not in the Today range")
	}
	if calls := g.activityCalls(); len(calls) != 1 || !strings.Contains(calls[0], "from=2026-12-06") {
		t.Errorf("the account page made %v, want one call from the UTC day that holds Tokyo's midnight", calls)
	}

	// West of Greenwich the viewer's midnight is later than UTC's: 08:00 UTC in Los Angeles.
	g.forgetCalls()
	g.getIn("/account?range=7d", "America/Los_Angeles")
	if calls := g.activityCalls(); len(calls) != 1 || !strings.Contains(calls[0], "from=2026-11-29") {
		t.Errorf("the account page made %v, want from=2026-11-29", calls)
	}
}

func TestZone_UnusableCookie_FallsBackToUTC(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = zoneActivity
	for _, zone := range []string{"", "Local", "Mars/Olympus", "../../etc/passwd", "/etc/localtime", strings.Repeat("x", 5000)} {
		body := g.getIn("/transactions", zone).Body.String()
		if !strings.Contains(body, "Today, 16:49") || !strings.Contains(body, "Times in UTC.") {
			t.Errorf("tz cookie %.20q: want UTC times and the UTC caption:\n%s", zone, body)
		}
	}
}

func TestZone_ScriptIsServedFromStaticAndEveryPageLoadsIt(t *testing.T) {
	g := newRig(t)
	js := g.do("GET", "/static/tz.js", nil, "")
	if js.Code != http.StatusOK || !strings.Contains(js.Body.String(), `"tz="`) || !strings.Contains(js.Body.String(), "resolvedOptions().timeZone") {
		t.Fatalf("GET /static/tz.js = %d: %s", js.Code, js.Body.String())
	}
	// A page that answered a form post must not send the form again when the zone is learned.
	if !strings.Contains(js.Body.String(), "location.replace(location.href)") || strings.Contains(js.Body.String(), "location.reload()") {
		t.Error("tz.js must load the page again with a GET (location.replace), never reload()")
	}
	for _, p := range []string{"/login", "/signup", "/account", "/transactions", "/api-clients", "/nowhere"} {
		body := g.get(p).Body.String()
		mustContain(t, body, `<script src="/static/tz.js"></script>`)
		// The page's CSP allows scripts from /static only, so any other script would not run.
		if n := strings.Count(body, "<script"); n != 2 || strings.Contains(body, " onclick=") || strings.Contains(body, "<script>") {
			t.Errorf("%s has %d script tags or an inline script, want the two from /static", p, n)
		}
	}
}

// The server's clock is the wall clock in the machine's own zone, and the ops pages must still say and show UTC.
func TestZone_OpsPagesStayInUTCWhateverTheClocksZone(t *testing.T) {
	g := newOpsRig(t, "", "")
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	g.now = testNow.In(tokyo)
	g.ledger.holds = []*ledgerv1.Hold{{Id: "h2", LifecycleId: "lc-new", AuthorizedMinor: 42_00, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE,
		CreatedAt: timestamppb.New(testNow.Add(-time.Minute)), UpdatedAt: timestamppb.New(testNow.Add(-time.Minute))}}
	mustContain(t, g.do("GET", "/ops/timeline", nil).Body.String(), "Today, 17:59", "Times in UTC.")
}
