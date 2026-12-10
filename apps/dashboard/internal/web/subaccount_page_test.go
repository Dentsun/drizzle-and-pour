package web_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// An agent's sub-account that holds $35.00 for a coffee shop, has posted a $12.00 purchase and was funded with $100.00.
// The clock is 2026-12-06 18:00 UTC.
const (
	agentSubaccount = `{"id":"a1","account_id":"` + accountID + `","name":"Shopping agent","status":"active",
		"balance":{"posted_minor":8800,"held_minor":3500,"available_minor":5300},"card":{"last4":"4242","status":"active"}}`
	agentActivity = `{"holds":[
		{"id":"h1","lifecycle_id":"lc_8f3a21c4","held_minor":3500,"expires_at":"2026-12-12T23:00:00Z","created_at":"2026-12-06T17:04:00Z","merchant_name":"CORNER COFFEE SF"}],
		"transactions":[
		{"id":"t1","type":"clearing","business_date":"2026-12-06","amount_minor":-1200,"created_at":"2026-12-06T16:49:00Z","merchant_name":"BOOKS INC"},
		{"id":"t2","type":"subaccount_allocate","business_date":"2026-12-05","amount_minor":10000,"created_at":"2026-12-05T11:12:00Z"}],
		"next_cursor":"more"}`
	olderAgentActivity = `{"holds":[],"transactions":[
		{"id":"t3","type":"capture","business_date":"2026-12-01","amount_minor":-700,"created_at":"2026-12-01T09:00:00Z","merchant_name":"OLD BAR"}]}`
)

func agentRig(t *testing.T) *rig {
	g := newRig(t)
	g.fake.subDetail["a1"] = agentSubaccount
	g.fake.subActivity["a1"] = agentActivity
	g.fake.subActivity["a1:more"] = olderAgentActivity
	g.fake.subaccounts[""] = `{"subaccounts":[` + agentSubaccount + `]}`
	return g
}

func TestSubaccountPage_ShowsTheCardTheHoldAndThePostings(t *testing.T) {
	g := agentRig(t)
	body := g.get("/sub-accounts/a1").Body.String()
	mustContain(t, body, `<h1 class="t-title">Shopping agent</h1>`, `<span class="t-code">•••• 4242</span>`,
		"$53.00", "$35.00 on hold",
		`<h2 class="t-headline">On hold</h2>`, `<span class="name">CORNER COFFEE SF</span>`, "Today, 17:04 · Expires in 6 days", `<span class="ref">lc_8f3a21c4</span>`,
		`<span class="amount money-out">`+minus+`$35.00</span>`,
		`<h2 class="t-headline">Completed</h2>`, `<span class="name">BOOKS INC</span>`, `<span class="amount money-out">`+minus+`$12.00</span>`,
		`<span class="amount money-in">+$100.00</span>`,
		`<a id="show-more" class="link" href="/sub-accounts/a1?cursor=more"`)
	before(t, body, "On hold</h2>", "Completed</h2>")
	mustContain(t, body, "Moved to a sub-account") // a posting with no merchant keeps its type's title, as on the Transactions page

	// The same page again, as the poll asks for it: the sub-account's own URL, no whole page around it.
	frag := g.do("GET", "/sub-accounts/a1", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	mustContain(t, frag, `<div id="live" hx-get="/sub-accounts/a1" hx-trigger="every 2s" hx-swap="outerHTML">`, "CORNER COFFEE SF")
	if strings.Contains(frag, "<html") {
		t.Error("a poll gets the fragment alone")
	}
}

// The sub-account is read before anything else, so a foreign one stops the page there; the account is read for its currency.
func TestSubaccountPage_ReadsThisSubaccountFirst(t *testing.T) {
	g := agentRig(t)
	g.forgetCalls()
	g.get("/sub-accounts/a1")
	var got []string
	for _, c := range g.fake.calls {
		if !strings.HasPrefix(c, "GET /v1/me") {
			got = append(got, c)
		}
	}
	want := []string{"GET /v1/sub-accounts/a1", "GET /v1/sub-accounts/a1/transactions?limit=50", "GET /v1/accounts/" + accountID}
	if !slices.Equal(got, want) {
		t.Errorf("the page made %v, want %v", got, want)
	}
}

func TestSubaccountPage_ShowMoreFollowsTheCursorAndHasNoHoldPanel(t *testing.T) {
	g := agentRig(t)
	older := g.get("/sub-accounts/a1?cursor=more").Body.String()
	mustContain(t, older, `OLD BAR`, `<a id="first-page" class="link" href="/sub-accounts/a1"`, `hx-get="/sub-accounts/a1?cursor=more" hx-trigger="every 2s"`)
	if strings.Contains(older, "show-more") || strings.Contains(older, "lc_8f3a21c4") || strings.Contains(older, "On hold</h2>") {
		t.Error("the last page offers no more, and a page with a cursor has no holds (accounts-api sends them on the first page only)")
	}
}

func TestSubaccountPage_NoHoldsAndNoPostings(t *testing.T) {
	g := agentRig(t)
	g.fake.subActivity["a1"] = `{"holds":[],"transactions":[]}`
	mustContain(t, g.get("/sub-accounts/a1").Body.String(), "Nothing on hold.", "Nothing here yet.")
}

func TestSubaccountsPage_EachRowLinksToItsPage(t *testing.T) {
	g := agentRig(t)
	body := g.get("/sub-accounts").Body.String()
	mustContain(t, body, `<a id="open-a1" class="namelink" href="/sub-accounts/a1"><span class="name">Shopping agent</span></a>`)
}

func TestAccountShelf_EachCardLinksToItsPage(t *testing.T) {
	g := agentRig(t)
	body := g.get("/account").Body.String()
	mustContain(t, body, `href="/sub-accounts/a1"`, `<a id="view-all-card" class="shelf-card shelf-more" href="/sub-accounts"`)
}

// A sub-account that is not the customer's is, to accounts-api, the same 404 as one that does not exist, and the page
// shows nothing of it: not even the customer's own sub-accounts.
func TestSubaccountPage_AnotherCustomersSubaccount_IsNotFound(t *testing.T) {
	g := agentRig(t)
	g.fake.subActivity["b9"] = `{"holds":[{"id":"h9","lifecycle_id":"lc_foreign","held_minor":99900,"expires_at":"2026-12-12T23:00:00Z","created_at":"2026-12-06T17:04:00Z","merchant_name":"SOMEONE ELSE"}],"transactions":[]}`
	for _, id := range []string{"b9", "not-an-id", "..%2Fa1"} {
		rec := g.get("/sub-accounts/" + id)
		body := rec.Body.String()
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", id, rec.Code)
		}
		mustContain(t, body, "Sub-account not found", `href="/sub-accounts"`)
		for _, leak := range []string{"SOMEONE ELSE", "lc_foreign", "Shopping agent", "$999.00"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s: the not-found page shows %q", id, leak)
			}
		}
		if strings.Contains(body, "every 2s") {
			t.Errorf("%s: a page that does not exist has nothing to poll", id)
		}
	}
	for _, c := range g.fake.calls {
		if strings.Contains(c, "b9/transactions") {
			t.Error("the page read a foreign sub-account's activity after the sub-account itself was refused")
		}
	}
}

func TestSubaccountPage_ForbiddenIsNotFoundToo(t *testing.T) {
	g := agentRig(t)
	g.fake.subDetail["f1"] = agentSubaccount
	g.fake.subForbidden = true
	rec := g.get("/sub-accounts/f1")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Sub-account not found") {
		t.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSubaccountPage_FailedCall_ShowsTheNoticeAndKeepsPolling(t *testing.T) {
	g := agentRig(t)
	g.fake.subDown = true
	rec := g.do("GET", "/sub-accounts/a1?cursor=more", nil, g.fake.bearer, "HX-Request", "true")
	mustContain(t, rec.Body.String(), `role="alert"`, "accounts-api refused the request",
		`<div id="live" hx-get="/sub-accounts/a1?cursor=more" hx-trigger="every 2s" hx-swap="outerHTML">`)
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Reswap") != "outerHTML" {
		t.Errorf("got %d, HX-Reswap %q, want the notice to replace the whole box", rec.Code, rec.Header().Get("HX-Reswap"))
	}
}

// A cursor accounts-api refuses on the customer's own sub-account is a failure to show, not a missing page.
func TestSubaccountPage_BadCursorOnYourOwnSubaccount_IsAFailureNoticeNotNotFound(t *testing.T) {
	g := agentRig(t)
	rec := g.do("GET", "/sub-accounts/a1?cursor=bogus", nil, g.fake.bearer, "HX-Request", "true")
	body := rec.Body.String()
	mustContain(t, body, `role="alert"`, "accounts-api refused the request (invalid_request)", `hx-get="/sub-accounts/a1?cursor=bogus" hx-trigger="every 2s"`)
	if rec.Code != http.StatusOK || strings.Contains(body, "not found") {
		t.Errorf("got %d: %s", rec.Code, body)
	}
}

func TestSubaccountPage_NoSessionAndExpiredSession_GoToLogin(t *testing.T) {
	g := agentRig(t)
	if rec := g.do("GET", "/sub-accounts/a1", nil, ""); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("no session: got %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	g.fake.expired = true
	if rec := g.get("/sub-accounts/a1"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("expired session: got %d to %q", rec.Code, rec.Header().Get("Location"))
	}
}
