package web_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestAccount_StatusIsPlainTextAndOnlyForExceptions(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = `{"subaccounts":[
		{"id":"a1","name":"Shopper","status":"active","balance":{"posted_minor":100,"held_minor":0,"available_minor":100}},
		{"id":"a2","name":"Booker","status":"frozen","balance":{"posted_minor":100,"held_minor":0,"available_minor":100}},
		{"id":"a3","name":"Closer","status":"closing","balance":{"posted_minor":0,"held_minor":0,"available_minor":0}}]}`
	body := g.get("/account").Body.String()
	mustContain(t, body, `<span class="status status-warn">Frozen</span>`, `<span class="status">Closing</span>`, `<a class="shelf-card is-quiet" href="/sub-accounts/a2">`)
	if strings.Contains(body, ">Active<") {
		t.Error("the normal state must carry no label")
	}
}

func TestAccount_ShelfReadsSixInTheChosenSortAndShowsViewAll(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = manySubaccounts(8)

	g.forgetCalls()
	newest := g.get("/account").Body.String()
	before(t, newest, ">Sub 008<", ">Sub 007<")
	if strings.Contains(newest, ">Sub 002<") {
		t.Error("the shelf shows at most six sub-accounts")
	}
	mustContain(t, newest, `<span class="name">View all 8</span>`)
	if calls := g.fake.subaccountCalls(); len(calls) != 1 || !strings.Contains(calls[0], "limit=6") || !strings.Contains(calls[0], "sort=newest") {
		t.Errorf("the shelf made %v, want one call for six sub-accounts", calls)
	}

	g.forgetCalls()
	mustContain(t, g.get("/account?sort=active").Body.String(), `<a id="sort-active" href="/account?order=newest&amp;range=7d&amp;sort=active" aria-current="true"`)
	if calls := g.fake.subaccountCalls(); len(calls) != 1 || !strings.Contains(calls[0], "sort=active") {
		t.Errorf("sort=active made %v, want the shelf's sort sent to accounts-api", calls)
	}
	if strings.Contains(g.get("/account").Body.String(), "sort-balance") {
		t.Error("the shelf has no balance sort: balances are the ledger's")
	}
}

// The clock is 2026-12-06 18:00 UTC.
const accountActivity = `{"holds":[
	{"id":"h1","lifecycle_id":"LC-TODAY","held_minor":450,"expires_at":"2026-12-12T18:00:00Z","created_at":"2026-12-06T17:04:00Z"}],
	"transactions":[
	{"id":"t1","type":"refund","business_date":"2026-12-06","amount_minor":3500,"created_at":"2026-12-06T16:49:00Z"},
	{"id":"t2","type":"capture","business_date":"2026-12-05","amount_minor":-6000,"created_at":"2026-12-05T11:12:00Z"},
	{"id":"t3","type":"adjustment","business_date":"2026-12-01","amount_minor":30000,"created_at":"2026-12-01T09:30:00Z"},
	{"id":"t4","type":"subaccount_allocate","business_date":"2026-11-12","amount_minor":-2500,"created_at":"2026-11-12T10:15:00Z"}]}`

func TestAccount_ActivityShowsMoneyInAndOutWithHoldsInRange(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = accountActivity
	body := g.get("/account").Body.String()
	mustContain(t, body,
		`<div class="row is-hold">`, "Today, 17:04", `<span class="amount money-out">`+minus+`$4.50</span>`, `<span class="status status-warn">On hold</span>`,
		`<span class="amount money-in">+$35.00</span>`, `<span class="amount money-out">`+minus+`$60.00</span>`, "Yesterday, 11:12", "Dec 1, 09:30",
		"Showing 4 of 4")
	if strings.Contains(body, "Nov 12") {
		t.Error("a posting older than 7 days is outside the default range")
	}
	before(t, body, "Card payment", "Refund")
}

func TestAccount_ActivityRangeAndOrder(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = accountActivity
	today := g.get("/account?range=today").Body.String()
	mustContain(t, today, "Showing 2 of 2", `<a id="range-today" href="/account?order=newest&amp;range=today&amp;sort=newest" aria-current="true"`)
	if strings.Contains(today, "Yesterday") {
		t.Error("Today shows only today's rows")
	}
	month := g.get("/account?range=30d&order=oldest").Body.String()
	mustContain(t, month, "Showing 5 of 5", "Moved to a sub-account", `>Oldest first</a>`)
	before(t, month, "Nov 12", "Today, 17:04")
}

func TestAccount_ActivityShowsSixRowsAtMost(t *testing.T) {
	g := newRig(t)
	var rows []string
	for i := range 9 {
		rows = append(rows, fmt.Sprintf(`{"id":"t%d","type":"capture","business_date":"2026-12-06","amount_minor":-%d,"created_at":"2026-12-06T1%d:00:00Z"}`, i, 100+i, i))
	}
	g.fake.activity[""] = `{"holds":[],"transactions":[` + strings.Join(rows, ",") + `]}`
	body := g.get("/account").Body.String()
	if n := strings.Count(body, `class="row-main"`); n != 6 {
		t.Errorf("%d rows, want 6", n)
	}
	mustContain(t, body, "Showing 6 of 9", `<a id="view-all-tx" class="link" href="/transactions">View all transactions</a>`)
}

// activityCalls are the transaction-list calls the dashboard has made, as request URIs.
func (g *rig) activityCalls() []string {
	g.fake.mu.Lock()
	defer g.fake.mu.Unlock()
	var out []string
	for _, c := range g.fake.calls {
		if strings.HasPrefix(c, "GET ") && strings.Contains(c, "/transactions?") {
			out = append(out, strings.TrimPrefix(c, "GET "))
		}
	}
	return out
}

// sparkFrom is the from= of the account page's sparkline read on the test clock: local midnight 13 days back.
const sparkFrom = "from=2026-11-23"

// rangeCalls are the account page's activity calls other than the sparkline's.
func (g *rig) rangeCalls() []string {
	return slices.DeleteFunc(g.activityCalls(), func(c string) bool { return strings.Contains(c, sparkFrom) })
}

func TestAccountPage_RangeIsExactNotAtLeast(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = accountActivity // the clock is 2026-12-06, so the 7-day range starts on Nov 29
	g.forgetCalls()
	body := g.get("/account").Body.String()
	// One call asks for the dates the page shows; the ledger's answer is the range, so there is nothing to read back to. The
	// sparkline's own read is left out here.
	if calls := g.rangeCalls(); len(calls) != 1 || !strings.Contains(calls[0], "from=2026-11-29") || strings.Contains(calls[0], "cursor=") {
		t.Fatalf("the account page made %v, want one call with from=2026-11-29 and no cursor", calls)
	}
	mustContain(t, body, "Showing 4 of 4")
	if strings.Contains(body, "at least") {
		t.Error("the count is exact, so the page never says \"at least\"")
	}
	for rng, from := range map[string]string{"today": "2026-12-06", "30d": "2026-11-06"} {
		g.forgetCalls()
		g.get("/account?range=" + rng)
		if calls := g.rangeCalls(); len(calls) != 1 || !strings.Contains(calls[0], "from="+from) {
			t.Errorf("range %s made %v, want one call with from=%s", rng, calls, from)
		}
	}

	// A range with more than one page of postings says what it shows: the newest page, and it reads no further.
	busy := newRig(t)
	busy.fake.activity[""] = `{"holds":[],"transactions":[{"id":"t1","type":"capture","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T10:00:00Z"}],"next_cursor":"p2"}`
	busy.fake.activity["p2"] = `{"holds":[],"transactions":[{"id":"t0","type":"capture","business_date":"2026-12-05","amount_minor":-100,"created_at":"2026-12-05T10:00:00Z"}]}`
	busy.forgetCalls()
	mustContain(t, busy.get("/account").Body.String(), "Showing 1 of the newest 200 in this range")
	if calls := busy.rangeCalls(); len(calls) != 1 {
		t.Errorf("a busy range made %v, want one call", calls)
	}
	// With the sparkline's read, two calls in all, and neither follows a cursor.
	if calls := busy.activityCalls(); len(calls) != 2 || strings.Contains(strings.Join(calls, " "), "cursor=") {
		t.Errorf("a busy range made %v, want the range call and the sparkline call, no cursor", calls)
	}
}

func TestAccount_QueryIsNormalisedForThePoll(t *testing.T) {
	g := newRig(t)
	body := g.get(`/account?sort=%3Cscript%3E&range=99d&order=oldest&evil=1`).Body.String()
	mustContain(t, body, `<div id="live" hx-get="/account?order=oldest&amp;range=7d&amp;sort=newest" hx-trigger="every 2s"`)
	if strings.Contains(body, "evil") || strings.Contains(body, "script%3E") {
		t.Error("the poll URL must be rebuilt from known values")
	}
}

func TestAccount_ControlsAreHtmxFragmentRequests(t *testing.T) {
	g := newRig(t)
	body := g.get("/account").Body.String()
	for _, href := range []string{
		"/account?order=newest&amp;range=7d&amp;sort=recent",
		"/account?order=newest&amp;range=today&amp;sort=newest",
		"/account?order=newest&amp;range=30d&amp;sort=newest",
		"/account?order=oldest&amp;range=7d&amp;sort=newest",
	} {
		mustContain(t, body, `href="`+href+`"`, `hx-get="`+href+`" hx-push-url="true" hx-swap="outerHTML" hx-sync="#live:replace" hx-target="#live"`)
	}
	frag := g.do("GET", "/account?sort=recent", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	if strings.Contains(frag, "<html") {
		t.Error("a control gets the fragment alone")
	}
	mustContain(t, frag, `hx-get="/account?order=newest&amp;range=7d&amp;sort=recent" hx-trigger="every 2s"`)
}

func TestAccount_HasNoMoneyActionsItCannotDo(t *testing.T) {
	g := newRig(t)
	body := g.get("/account").Body.String()
	for _, fake := range []string{"Connect", `href="#"`} {
		if strings.Contains(body, fake) {
			t.Errorf("the page offers %q, which the dashboard cannot do yet", fake)
		}
	}
}
