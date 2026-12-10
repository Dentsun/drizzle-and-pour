package web_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// summaryOf is the balance-summary reply for the amounts in cents and the count of sub-accounts.
func summaryOf(available, total, pending int64, subaccounts int) string {
	return fmt.Sprintf(`{"currency":"USD","available_minor":%d,"total_minor":%d,"pending_minor":%d,"subaccount_count":%d}`, available, total, pending, subaccounts)
}

// heroOf is the markup of the #hero section: from its opening tag to the first closing one.
func heroOf(t *testing.T, body string) string {
	t.Helper()
	i := strings.Index(body, `<section id="hero"`)
	if i < 0 {
		t.Fatalf("no #hero in %s", body)
	}
	j := strings.Index(body[i:], "</section>")
	if j < 0 {
		t.Fatal("#hero is not closed")
	}
	return body[i : i+j]
}

func TestAccount_StripShowsAvailableTotalAndPendingFromTheSummary(t *testing.T) {
	g := newRig(t)
	g.fake.summary = summaryOf(9845, 1234567, 250, 3)
	body := g.get("/account").Body.String()
	hero := heroOf(t, body)
	mustContain(t, hero, `<span class="t-figure-xl">$98<small>.45</small></span>`, `<span id="strip-total" class="strip-figure">$12,345.67</span>`, `<span id="strip-pending" class="strip-figure">$2.50</span>`)
	before(t, hero, "Available", "Total")
	before(t, hero, "Total", "Pending")
	if strings.Contains(hero, "posted") {
		t.Error("the strip drops the main account's own posted minus held line: Pending now covers the sub-accounts too")
	}
}

func TestAccount_StripFigureIsAlwaysTheSummarys_NeverTheShelfsSum(t *testing.T) {
	g := newRig(t)
	// 30 sub-accounts of $1.00; the shelf shows six, so a page that added up its rows would say $6.00 or $30.00.
	g.fake.subaccounts[""] = manySubaccounts(30)
	g.fake.summary = summaryOf(9845, 555500, 1200, 30)
	g.forgetCalls()
	body := g.get("/account").Body.String()
	mustContain(t, heroOf(t, body), `$5,555.00`, `$12.00`)
	if n := strings.Count(body, `class="shelf-card`); n != 7 { // six cards and the "View all" card
		t.Errorf("%d shelf cards, want 6 and View all", n)
	}
	for _, sum := range []string{"$6.00", "$30.00"} {
		if strings.Contains(heroOf(t, body), sum) {
			t.Errorf("the strip shows %s, a sum of shelf rows", sum)
		}
	}
	mustContain(t, body, "$6.00 set aside across the 6 shown; 30 sub-accounts in all.") // the shelf keeps its own caveat
	var summaries int
	g.fake.mu.Lock()
	for _, c := range g.fake.calls {
		if strings.Contains(c, "/balance-summary") {
			summaries++
		}
	}
	g.fake.mu.Unlock()
	if summaries != 1 {
		t.Errorf("%d balance-summary calls for one render, want 1", summaries)
	}
}

func TestAccount_StripAvailableIsTheSummarys(t *testing.T) {
	g := newRig(t)
	g.fake.summary = summaryOf(-300, 0, 0, 0) // overdrawn after a return: the sign is kept
	mustContain(t, heroOf(t, g.get("/account").Body.String()), `<span class="t-figure-xl">`+minus+`$3<small>.00</small></span>`, `<span id="strip-total" class="strip-figure">$0.00</span>`)
}

func TestAccount_EachFigureHasAnIControlThatNamesWhatItCounts(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = manySubaccounts(8)
	g.fake.summary = summaryOf(9845, 12345, 2500, 8)
	body := g.get("/account").Body.String()
	hero := heroOf(t, body)
	for _, name := range []string{"available", "total", "pending"} {
		mustContain(t, hero, `<button id="info-`+name+`" class="info" type="button" popovertarget="tip-`+name+`"`)
		mustContain(t, body, `id="tip-`+name+`" class="tip" popover`)
		// A poll replaces #hero every 2 seconds, which would close a popover inside it: the text sits beside it.
		if strings.Contains(hero, `id="tip-`+name+`"`) {
			t.Errorf("the %s popover is inside #hero, so the poll would close it", name)
		}
	}
	mustContain(t, body, "Total is everything you hold across your main balance and 8 sub-accounts, including payments not cleared yet.")
	mustContain(t, body, `popovertarget="tip-setaside"`, `id="tip-setaside" class="tip" popover`, "only the rows shown")
	if strings.Contains(body, "<script>") {
		t.Error("the popovers need no inline script")
	}
	for _, bad := range []string{` style="`, "onclick", "javascript:"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page has %q, which its CSP blocks", bad)
		}
	}
}

func TestAccount_TotalTipCountsSubaccountsInWords(t *testing.T) {
	for count, want := range map[int]string{
		0: "Total is everything you hold in your main balance, including payments not cleared yet.",
		1: "across your main balance and 1 sub-account, including",
	} {
		g := newRig(t)
		g.fake.summary = summaryOf(9845, 12345, 2500, count)
		mustContain(t, g.get("/account").Body.String(), want)
	}
}

func TestAccount_SummaryFailure_ShowsTheMainBalanceAloneWithANotice(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusForbidden} {
		g := newRig(t)
		g.fake.summaryFails = status
		rec := g.get("/account")
		if rec.Code != http.StatusOK {
			t.Fatalf("summary %d: page %d, want 200 with the main balance", status, rec.Code)
		}
		body := rec.Body.String()
		hero := heroOf(t, body)
		mustContain(t, hero, `<span class="t-figure-xl">$98<small>.45</small></span>`, "Total and Pending are not available right now")
		for _, partial := range []string{"strip-total", "strip-pending", "tip-total", "tip-pending"} {
			if strings.Contains(body, partial) {
				t.Errorf("summary %d: the page has %q, a partial total", status, partial)
			}
		}
		mustContain(t, body, "Sub-accounts", "Recent activity") // the rest of the page still renders
	}
}

func TestAccount_SummarySessionEnded_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.summaryFails = http.StatusUnauthorized
	if rec := g.get("/account"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("got %d to %q, want 303 to /login", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAccount_PollFragmentCarriesTheStripInsideHero(t *testing.T) {
	g := newRig(t)
	g.fake.summary = summaryOf(9845, 777700, 100, 2)
	frag := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	mustContain(t, heroOf(t, frag), `$7,777.00`, `id="strip-pending"`)
	mustContain(t, frag, `hx-select-oob="#hero,#activity,#shelf:innerHTML"`)
}
