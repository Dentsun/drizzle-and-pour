package web_test

import (
	"fmt"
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
	if strings.Contains(body, "Show more") {
		t.Error("no Show more when all rows show")
	}
}

func TestSubaccounts_FilterSearchAndSort(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	frozen := g.get("/sub-accounts?filter=frozen").Body.String()
	mustContain(t, frozen, "NFT collector", "Gift agent", "Showing 2 of 2", ">All 5</a>", `<input type="hidden" name="filter" value="frozen">`)
	// The rows' names only: the Move money form offers every sub-account whatever the filter.
	if strings.Contains(frozen, `<span class="name">Shopping agent</span>`) {
		t.Error("the frozen filter shows frozen sub-accounts only")
	}

	found := g.get("/sub-accounts?q=agent&filter=active").Body.String()
	mustContain(t, found, "Shopping agent", "Ads agent", "Research AGENT", "Showing 3 of 3", `value="agent"`)
	none := g.get("/sub-accounts?q=zzz").Body.String()
	mustContain(t, none, "No sub-accounts match.", "Showing 0 of 0")

	byBalance := g.get("/sub-accounts?sort=balance").Body.String()
	before(t, byBalance, "Ads agent", "Gift agent")
	before(t, byBalance, "Gift agent", "Research AGENT")
	mustContain(t, byBalance, `<a id="sort-balance" href="/sub-accounts?filter=all&amp;show=20&amp;sort=balance" aria-current="true"`)
}

func TestSubaccounts_ShowMorePagesTwentyAtATime(t *testing.T) {
	g := newRig(t)
	var subs []string
	for i := 1; i <= 25; i++ {
		subs = append(subs, fmt.Sprintf(`{"id":"a%d","name":"Sub %02d","status":"active","balance":{"posted_minor":100,"held_minor":0,"available_minor":100}}`, i, i))
	}
	g.fake.subaccounts[""] = `{"subaccounts":[` + strings.Join(subs, ",") + `]}`
	first := g.get("/sub-accounts").Body.String()
	mustContain(t, first, "Sub 20", "Showing 20 of 25",
		`<a id="show-more" class="link" href="/sub-accounts?filter=all&amp;show=40&amp;sort=newest" hx-get="/sub-accounts?filter=all&amp;show=40&amp;sort=newest" hx-push-url="true" hx-swap="outerHTML" hx-sync="#live:replace" hx-target="#live">Show more</a>`)
	if strings.Contains(first, `<span class="name">Sub 21</span>`) {
		t.Error("the first page shows 20 rows")
	}
	all := g.get("/sub-accounts?show=40").Body.String()
	mustContain(t, all, "Sub 25", "Showing 25 of 25", `hx-get="/sub-accounts?filter=all&amp;show=40&amp;sort=newest" hx-trigger="every 2s"`)
}

func TestSubaccounts_ControlsAreHtmxRequestsAndTheSearchSurvivesThePoll(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = fiveSubaccounts
	body := g.get("/sub-accounts?filter=active&q=ads").Body.String()
	mustContain(t, body,
		`<form class="search" role="search" method="get" action="/sub-accounts" hx-get="/sub-accounts" hx-trigger="input delay:300ms, submit" hx-target="#live" hx-swap="outerHTML" hx-push-url="true" hx-sync="#live:replace">`,
		`<input type="search" id="q" name="q" value="ads"`, `hx-preserve="true"`,
		`<a id="filter-frozen" class="chip" href="/sub-accounts?filter=frozen&amp;q=ads&amp;show=20&amp;sort=newest" hx-get="/sub-accounts?filter=frozen&amp;q=ads&amp;show=20&amp;sort=newest"`,
		`<div id="live" hx-get="/sub-accounts?filter=active&amp;q=ads&amp;show=20&amp;sort=newest" hx-trigger="every 2s"`)
}

func TestSubaccounts_QueryIsNormalisedForThePoll(t *testing.T) {
	g := newRig(t)
	long := strings.Repeat("é", 150)
	body := g.get("/sub-accounts?filter=closed&sort=x&show=-7&q=" + long).Body.String()
	mustContain(t, body, `hx-get="/sub-accounts?filter=all&amp;q=`+strings.Repeat("%C3%A9", 100)+`&amp;show=20&amp;sort=newest"`)
	if big := g.get("/sub-accounts?show=999999").Body.String(); !strings.Contains(big, "show=200&amp;") {
		t.Error("show is capped at the 200 sub-accounts the page reads")
	}
}
