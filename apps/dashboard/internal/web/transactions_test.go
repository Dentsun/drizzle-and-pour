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
		`<h2 class="t-headline">On hold</h2>`, `<h2 class="t-headline">Completed</h2>`, `<span class="chip-icon" aria-hidden="true">`,
		"Today, 17:04 · Expires in 6 days", "Today, 16:30 · Expires within a day", `<span class="ref">lc_8f3a21c4</span>`,
		`<span class="amount money-out">`+minus+`$35.00</span>`, `<span class="amount money-out">`+minus+`$60.00</span>`,
		`<span class="amount money-in">+$35.00</span>`, `<span class="caption">Refund</span>`,
		"Moved to a sub-account", "Returned from a sub-account", `<span class="caption">Transfer</span>`,
		"Showing the newest 200. Older postings are not listed yet.")
	// Status is plain text: the page has no badge or pill markup for a state, and completed rows carry their kind only.
	for _, bad := range []string{"badge", "pill", "dot"} {
		if strings.Contains(body, `class="`+bad) {
			t.Errorf("found a %s", bad)
		}
	}
	for _, c := range g.fake.calls {
		if strings.Contains(c, "/transactions") && !strings.Contains(c, "limit=200") {
			t.Errorf("call %s, want one page of 200", c)
		}
		if strings.Contains(c, "cursor=more") {
			t.Error("the transactions page reads one page")
		}
	}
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
	if strings.Contains(body, "Showing the newest") {
		t.Error("no cut-off note when every posting fits")
	}
}
