package web_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// fiveSubaccounts are three active and two frozen; Ads holds 60.00 of its 540.00.
const fiveSubaccounts = `{"subaccounts":[
	{"id":"a1","name":"Shopping agent","status":"active","balance":{"posted_minor":5000,"held_minor":750,"available_minor":4250}},
	{"id":"a2","name":"NFT collector","status":"frozen","balance":{"posted_minor":2500,"held_minor":0,"available_minor":2500}},
	{"id":"a3","name":"Ads agent","status":"active","balance":{"posted_minor":54000,"held_minor":6000,"available_minor":48000}},
	{"id":"a4","name":"Gift agent","status":"frozen","balance":{"posted_minor":15000,"held_minor":0,"available_minor":15000}},
	{"id":"a5","name":"Research AGENT","status":"active","balance":{"posted_minor":10500,"held_minor":0,"available_minor":10500}}]}`

// manySubaccounts is n active sub-accounts named "Sub 001".., newest first.
func manySubaccounts(n int) string {
	var subs []string
	for i := n; i >= 1; i-- {
		subs = append(subs, fmt.Sprintf(`{"id":"a%d","name":"Sub %03d","status":"active","balance":{"posted_minor":100,"held_minor":0,"available_minor":100}}`, i, i))
	}
	return `{"subaccounts":[` + strings.Join(subs, ",") + `]}`
}

func (g *rig) forgetCalls() {
	g.fake.mu.Lock()
	defer g.fake.mu.Unlock()
	g.fake.calls = nil
}

// firstListCall loads the page and returns the query of the first sub-account list call it made: the one that reads the rows.
func firstListCall(t *testing.T, g *rig, path string) (body string, query url.Values) {
	t.Helper()
	g.forgetCalls()
	body = g.get(path).Body.String()
	calls := g.fake.subaccountCalls()
	if len(calls) == 0 {
		t.Fatalf("%s made no sub-account list call", path)
	}
	u, err := url.Parse(calls[0])
	if err != nil {
		t.Fatal(err)
	}
	return body, u.Query()
}

func TestSubaccounts_SetAsideChipsAndRowsMatchTheScreen(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	body := g.get("/sub-accounts").Body.String()
	// 42.50 + 25.00 + 480.00 + 150.00 + 105.00 available.
	mustContain(t, body, `<h1 class="t-title">Sub-accounts</h1>`, `<span class="t-figure-lg">$802.50</span>`, "Across 5 sub-accounts.",
		`aria-current="true"`, ">All 5</a>", ">Active 3</a>", ">Frozen 2</a>",
		`<div class="cols has-card"><span>Sub-account</span> <span>Card</span> <span class="right">Available</span></div>`,
		"$7.50 on hold", "$60.00 on hold", `<div class="trow has-card is-quiet">`, `<span class="status status-warn">Frozen</span>`, "Showing 5 of 5")
	if strings.Count(body, " on hold</span>") != 2 {
		t.Error("the on-hold note shows only where there is a hold")
	}
	if strings.Contains(body, "Next page") {
		t.Error("no Show more when all rows show")
	}
}

func TestSubaccountsPage_FilterSearchAndSortAreSentToAccountsAPI(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	body, q := firstListCall(t, g, "/sub-accounts?filter=frozen")
	mustContain(t, body, "NFT collector", "Gift agent", "Showing 2 of 2", ">All 5</a>", `<input type="hidden" name="filter" value="frozen">`)
	if q.Get("status") != "frozen" || q.Get("q") != "" || q.Get("sort") != "newest" || q.Get("limit") != "20" {
		t.Errorf("frozen filter sent %v, want status=frozen, sort=newest and limit=20", q)
	}
	// The rows' names only: the Move money form offers every sub-account whatever the filter.
	if strings.Contains(body, `<span class="name">Shopping agent</span>`) {
		t.Error("the frozen filter shows frozen sub-accounts only")
	}

	body, q = firstListCall(t, g, "/sub-accounts?q=agent&filter=active&sort=recent")
	mustContain(t, body, "Shopping agent", "Ads agent", "Research AGENT", "Showing 3 of 3", `value="agent"`)
	if q.Get("status") != "active" || q.Get("q") != "agent" || q.Get("sort") != "recent" {
		t.Errorf("search sent %v, want status=active, q=agent and sort=recent", q)
	}
	body, q = firstListCall(t, g, "/sub-accounts?q=zzz")
	mustContain(t, body, "No sub-accounts match.", "Showing 0 of 0")
	if q.Has("status") {
		t.Errorf("filter=all sent %v, want no status", q)
	}
}

func TestSubaccountsPage_HasNoBalanceSort(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	body, q := firstListCall(t, g, "/sub-accounts?sort=balance")
	if strings.Contains(body, "sort-balance") || strings.Contains(body, "sort=balance") || q.Get("sort") != "newest" {
		t.Errorf("sort=balance sent sort=%q, or the page links it: balances are the ledger's, so accounts-api cannot sort by them", q.Get("sort"))
	}
}

func TestSubaccountsPage_NextPageFollowsTheCursorToTheEnd(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = manySubaccounts(1250)
	first, q := firstListCall(t, g, "/sub-accounts")
	mustContain(t, first, "Sub 1250", "Sub 1231", "Showing 20 of 1250",
		`<a id="next-page" class="link" href="/sub-accounts?cursor=after-20&amp;filter=all&amp;sort=newest" hx-get="/sub-accounts?cursor=after-20&amp;filter=all&amp;sort=newest" hx-push-url="true" hx-swap="outerHTML" hx-sync="#live:replace" hx-target="#live">Next page</a>`)
	if strings.Contains(first, "First page") || strings.Contains(first, `<span class="name">Sub 1230</span>`) {
		t.Error("the first page shows 20 rows and no First page link")
	}
	if q.Get("limit") != "20" || q.Has("cursor") {
		t.Errorf("first page sent %v, want limit=20 and no cursor: the page reads what it shows", q)
	}

	// A row past 500 is reachable by paging, and the poll re-reads only this page from its cursor.
	g.forgetCalls()
	deep := g.get("/sub-accounts?cursor=after-600").Body.String()
	mustContain(t, deep, "Sub 650", "Sub 631", "20 sub-accounts on this page; 1250 match in all", `id="first-page"`,
		`hx-get="/sub-accounts?cursor=after-600&amp;filter=all&amp;sort=newest" hx-trigger="every 2s"`, `href="/sub-accounts?cursor=after-620&amp;filter=all&amp;sort=newest"`)
	calls := g.fake.subaccountCalls()
	if len(calls) == 0 || !strings.Contains(calls[0], "cursor=after-600") || !strings.Contains(calls[0], "limit=20") {
		t.Errorf("a page at a cursor made %v, want one call of limit=20 from that cursor", calls)
	}

	last := g.get("/sub-accounts?cursor=after-1240").Body.String()
	mustContain(t, last, "10 sub-accounts on this page", `id="first-page"`)
	if strings.Contains(last, "Next page") {
		t.Error("no Next page on the last page")
	}
}

func TestSubaccountsPage_SetAsideSaysWhenItSumsOnlyTheRowsShown(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = manySubaccounts(25)
	// 20 rows of 1.00.
	mustContain(t, g.get("/sub-accounts").Body.String(), `<span class="t-figure-lg">$20.00</span>`, "Across the 20 sub-accounts shown below; the total may be higher.")
	mustContain(t, g.get("/sub-accounts?cursor=after-20").Body.String(), `<span class="t-figure-lg">$5.00</span>`, "Across the 5 sub-accounts shown below; the total may be higher.")
	mustContain(t, g.get("/sub-accounts?q=Sub+01").Body.String(), "Across the 10 sub-accounts shown below; the total may be higher.")
}

func TestSubaccountsPage_MoveOptionsAreActiveThenFrozenUpToOneHundred(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	g.forgetCalls()
	g.get("/sub-accounts")
	calls := strings.Join(g.fake.subaccountCalls(), " ")
	// Three active ones fill 3 of the 100 places; frozen ones may take the other 97.
	mustContain(t, calls, "limit=100&status=active", "limit=97&status=frozen")
}

func TestSubaccounts_ControlsAreHtmxRequestsAndTheSearchSurvivesThePoll(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	body := g.get("/sub-accounts?filter=active&q=ads").Body.String()
	mustContain(t, body,
		`<form class="search" role="search" method="get" action="/sub-accounts" hx-get="/sub-accounts" hx-trigger="input delay:300ms, submit" hx-target="#live" hx-swap="outerHTML" hx-push-url="true" hx-sync="#live:replace">`,
		`<input type="search" id="q" name="q" value="ads"`, `hx-preserve="true"`,
		`<a id="filter-frozen" class="chip" href="/sub-accounts?filter=frozen&amp;q=ads&amp;sort=newest" hx-get="/sub-accounts?filter=frozen&amp;q=ads&amp;sort=newest"`,
		`<div id="live" hx-get="/sub-accounts?filter=active&amp;q=ads&amp;sort=newest" hx-trigger="every 2s"`)
}

func TestSubaccounts_QueryIsNormalisedForThePoll(t *testing.T) {
	g := newRig(t)
	long := strings.Repeat("é", 150)
	body := g.get("/sub-accounts?filter=closed&sort=x&q=" + long).Body.String()
	mustContain(t, body, `hx-get="/sub-accounts?filter=all&amp;q=`+strings.Repeat("%C3%A9", 100)+`&amp;sort=newest"`)
	if big := g.get("/sub-accounts?cursor=" + strings.Repeat("x", 600)).Body.String(); strings.Contains(big, "cursor=") {
		t.Error("a cursor longer than any accounts-api issues is not forwarded")
	}
}
