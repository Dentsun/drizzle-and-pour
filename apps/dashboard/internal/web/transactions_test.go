package web_test

import (
	"strings"
	"testing"
)

// The clock is 2026-12-06 18:00 UTC.
const someActivity = `{"holds":[
	{"id":"h1","lifecycle_id":"lc_8f3a21c4","held_minor":3500,"expires_at":"2026-12-12T23:00:00Z","created_at":"2026-12-06T17:04:00Z"},
	{"id":"h2","lifecycle_id":"lc_51d09b7e","held_minor":1500,"expires_at":"2026-12-06T20:00:00Z","created_at":"2026-12-06T16:30:00Z"}],
	"transactions":[
	{"id":"t1","type":"capture","business_date":"2026-12-06","amount_minor":-6000,"created_at":"2026-12-06T17:02:00Z"},
	{"id":"t2","type":"refund","business_date":"2026-12-06","amount_minor":3500,"created_at":"2026-12-06T16:49:00Z"},
	{"id":"t3","type":"subaccount_allocate","business_date":"2026-12-05","amount_minor":-12000,"created_at":"2026-12-05T11:12:00Z"},
	{"id":"t4","type":"subaccount_return","business_date":"2026-12-05","amount_minor":500,"created_at":"2026-12-05T11:10:00Z"}],
	"next_cursor":"more"}`

func TestTransactions_MatchTheScreen(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = someActivity
	body := g.get("/transactions").Body.String()
	mustContain(t, body, `<h1 class="t-title">Transactions</h1>`,
		`<h2 class="t-headline">On hold</h2>`, `<h2 class="t-headline">Completed</h2>`,
		"Today, 17:04 · Expires in 6 days", "Today, 16:30 · Expires within a day", `<span class="ref">lc_8f3a21c4</span>`,
		`<span class="amount money-out">`+minus+`$35.00</span>`, `<span class="amount money-out">`+minus+`$60.00</span>`,
		`<span class="amount money-in">+$35.00</span>`, `<span class="caption">Refund</span>`,
		"Moved to a sub-account", "Returned from a sub-account", `<span class="caption">Transfer</span>`)
	if strings.Contains(body, "chip-icon") {
		t.Error("a panel title stands alone, with no icon chip beside it")
	}
	// Status is plain text: the page has no badge or pill markup for a state, and completed rows carry their kind only.
	for _, bad := range []string{"badge", "pill", "dot"} {
		if strings.Contains(body, `class="`+bad) {
			t.Errorf("found a %s", bad)
		}
	}
	for _, c := range g.activityCalls() {
		if !strings.Contains(c, "limit=50") || strings.Contains(c, "cursor=") {
			t.Errorf("call %s, want the first page of 50", c)
		}
	}
}

// olderActivity is the page after someActivity's cursor: accounts-api sends no holds on a page with a cursor.
const olderActivity = `{"holds":[],"transactions":[
	{"id":"t5","type":"capture","business_date":"2026-12-01","amount_minor":-700,"created_at":"2026-12-01T09:00:00Z"},
	{"id":"t6","type":"refund","business_date":"2026-11-30","amount_minor":200,"created_at":"2026-11-30T09:00:00Z"}]}`

func TestTransactionsPage_ShowMoreFollowsNextCursor(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = someActivity
	g.fake.activity["more"] = olderActivity
	first := g.get("/transactions").Body.String()
	mustContain(t, first, `<a id="show-more" class="link" href="/transactions?cursor=more&amp;filter=all"`,
		`hx-get="/transactions?cursor=more&amp;filter=all" hx-push-url="true"`, ">Show more</a>")
	if strings.Contains(first, "first-page") {
		t.Error("the first page has no way back to itself")
	}
	if strings.Contains(first, "Showing the newest") {
		t.Error("the page no longer claims to show only the newest rows")
	}

	g.forgetCalls()
	older := g.get("/transactions?cursor=more&filter=all").Body.String()
	if calls := g.activityCalls(); len(calls) != 1 || !strings.Contains(calls[0], "cursor=more") || !strings.Contains(calls[0], "limit=50") {
		t.Fatalf("the next page made %v, want one call with cursor=more and limit=50", calls)
	}
	mustContain(t, older, "$7.00", "+$2.00", `<a id="first-page" class="link" href="/transactions?filter=all"`,
		`hx-get="/transactions?cursor=more&amp;filter=all" hx-trigger="every 2s"`)
	if strings.Contains(older, "show-more") || strings.Contains(older, "Nothing on hold") || strings.Contains(older, "lc_8f3a21c4") {
		t.Error("the last page offers no more, and a page with a cursor has no hold panel (accounts-api sends holds on the first page only)")
	}

	// A filter and the cursor travel together.
	mustContain(t, g.get("/transactions?cursor=more&filter=refunds").Body.String(), `href="/transactions?filter=refunds"`, "+$2.00")
}

func TestTransactionsPage_FilteredPageWithNothingSaysMoreMayFollow(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[],"transactions":[{"id":"t1","type":"capture","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T10:00:00Z"}],"next_cursor":"more"}`
	mustContain(t, g.get("/transactions?filter=refunds").Body.String(), "None on this page. Show more looks further back.", `id="show-more"`)
}

func TestTransactions_FilterPills(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = someActivity
	all := g.get("/transactions").Body.String()
	for _, f := range []string{"all", "hold", "done", "refunds"} {
		href := "/transactions?filter=" + f
		mustContain(t, all, `href="`+href+`"`, `hx-get="`+href+`" hx-push-url="true" hx-swap="outerHTML" hx-sync="#live:replace" hx-target="#live"`)
	}
	mustContain(t, all, `<a id="filter-all" class="chip" href="/transactions?filter=all" aria-current="true"`)

	holds := g.get("/transactions?filter=hold").Body.String()
	if !strings.Contains(holds, "lc_8f3a21c4") || strings.Contains(holds, "Completed</h2>") {
		t.Error("On hold shows the holds only")
	}
	done := g.get("/transactions?filter=done").Body.String()
	if strings.Contains(done, "lc_8f3a21c4") || !strings.Contains(done, "Moved to a sub-account") {
		t.Error("Completed shows the postings only")
	}
	refunds := g.get("/transactions?filter=refunds").Body.String()
	mustContain(t, refunds, `<h2 class="t-headline">Refunds</h2>`, "+$35.00", `hx-get="/transactions?filter=refunds" hx-trigger="every 2s"`)
	if strings.Contains(refunds, "$60.00") || strings.Contains(refunds, "Moved to") {
		t.Error("Refunds shows refunds only")
	}
}

func TestTransactions_Empty(t *testing.T) {
	g := newRig(t)
	body := g.get("/transactions").Body.String()
	mustContain(t, body, "Nothing on hold.", "Nothing here yet.")
	if strings.Contains(body, "show-more") {
		t.Error("no Show more when every posting fits")
	}
}
