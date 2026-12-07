package web

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/a-h/templ"
)

// oneOf is the query value for key when it is def or one of others, else def. Pages read their query only through it,
// so a poll URL is rebuilt from known values and never echoes what the browser sent.
func oneOf(q url.Values, key, def string, others ...string) string {
	if v := q.Get(key); slices.Contains(others, v) {
		return v
	}
	return def
}

// link is path with the given key and value pairs as its query; a pair with an empty value is left out.
func link(path string, kv ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// swapTo makes a link an htmx control: it fetches href as a fragment, replaces the live box with it and puts href in
// the address bar. It replaces a poll already in flight, so a stale poll cannot undo the choice.
func swapTo(href string) templ.Attributes {
	return templ.Attributes{"hx-get": href, "hx-target": "#live", "hx-swap": "outerHTML", "hx-push-url": "true", "hx-sync": "#live:replace"}
}

// signedMoney is an amount that moved: "+$35.00" in, "−$35.00" out.
func signedMoney(minor int64, currency string) string {
	if minor > 0 {
		return "+" + FormatMoney(minor, currency)
	}
	return FormatMoney(minor, currency)
}

// moneyClass colours money in green and money out dark red.
func moneyClass(minor int64) string {
	switch {
	case minor > 0:
		return "money-in"
	case minor < 0:
		return "money-out"
	}
	return ""
}

// setAside is what the sub-accounts can spend now, in total: the sum of the Available figures the page shows.
func setAside(subs []subaccount) int64 {
	var sum int64
	for _, a := range subs {
		if a.Balance != nil {
			sum += a.Balance.Available
		}
	}
	return sum
}

// sortByAvailable puts the largest Available first; a sub-account without a balance goes last.
func sortByAvailable(subs []subaccount) {
	available := func(a subaccount) int64 {
		if a.Balance == nil {
			return math.MinInt64
		}
		return a.Balance.Available
	}
	slices.SortStableFunc(subs, func(a, b subaccount) int { return cmp.Compare(available(b), available(a)) })
}

// sortByLastUsed puts the most recently used first; a sub-account never used goes last. The sort is stable, so ties keep
// the order the list came in (newest first).
func sortByLastUsed(subs []subaccount) {
	slices.SortStableFunc(subs, func(a, b subaccount) int {
		switch {
		case a.LastUsedAt == nil && b.LastUsedAt == nil:
			return 0
		case a.LastUsedAt == nil:
			return 1
		case b.LastUsedAt == nil:
			return -1
		}
		return b.LastUsedAt.Compare(*a.LastUsedAt)
	})
}

// sortByActivity puts the most card transactions in the last seven days first; ties keep the order the list came in.
func sortByActivity(subs []subaccount) {
	slices.SortStableFunc(subs, func(a, b subaccount) int { return cmp.Compare(b.Transactions7d, a.Transactions7d) })
}

// shelfFoot is the line under a shelf card: the week's transaction count when the sort is Most active, else when the
// sub-account was last used.
func shelfFoot(a subaccount, sort string, now time.Time) string {
	if sort == "active" {
		if a.Transactions7d == 1 {
			return "1 transaction this week"
		}
		return fmt.Sprintf("%d transactions this week", a.Transactions7d)
	}
	if a.LastUsedAt == nil {
		return "Not used yet"
	}
	return "Used " + when(*a.LastUsedAt, now)
}

// cardMask is a card as the pages show it: the last four digits behind a mask.
func cardMask(c *cardSummary) string { return "•••• " + c.Last4 }

// sortSubaccounts orders a list by the sort a page asked for; newest, the order accounts-api lists them in, changes nothing.
func sortSubaccounts(subs []subaccount, sort string) {
	switch sort {
	case "balance":
		sortByAvailable(subs)
	case "recent":
		sortByLastUsed(subs)
	case "active":
		sortByActivity(subs)
	}
}

// statusLabel names a sub-account state that is not the normal one; active has no label.
func statusLabel(status string) string {
	if status == "active" || status == "" {
		return ""
	}
	return strings.ToUpper(status[:1]) + status[1:]
}

// activityRow is one hold or posting as the pages show it. Amount is signed: a hold is money out.
type activityRow struct {
	Title, When, Expires, Ref, Kind string
	Amount                          int64
	Hold                            bool
	at                              time.Time
}

// shortcut: postings name no sub-account; title transfers by sub-account name when the page has the list.
func holdRow(h hold, now time.Time) activityRow {
	title := "Card payment"
	if h.MerchantName != "" {
		title = h.MerchantName
	}
	return activityRow{Title: title, When: when(h.CreatedAt, now), Expires: expiresIn(h.ExpiresAt, now), Ref: h.LifecycleID, Amount: -h.Held, Hold: true, at: h.CreatedAt}
}

func postingRow(p posting, now time.Time) activityRow {
	title, kind := postingLabel(p.Type)
	if p.MerchantName != "" {
		switch p.Type {
		case "capture", "clearing":
			title = p.MerchantName
		case "refund":
			title = "Refund from " + p.MerchantName
		}
	}
	return activityRow{Title: title, When: when(p.CreatedAt, now), Kind: kind, Amount: p.Amount, at: p.CreatedAt}
}

// postingLabel turns a posting type into a row title and a one-word kind.
func postingLabel(typ string) (title, kind string) {
	switch typ {
	case "capture", "clearing":
		return "Card payment", "Purchase"
	case "refund":
		return "Refund", "Refund"
	case "adjustment":
		return "Adjustment", "Adjustment"
	case "deposit_ach":
		return "Bank deposit", "Deposit"
	// accounts-api names a chain deposit "deposit" in usd mode; the stored name must not show USDC either.
	case "deposit", "deposit_usdc":
		return "Deposit", "Deposit"
	case "ach_return":
		return "Bank return", "Return"
	case "subaccount_allocate":
		return "Moved to a sub-account", "Transfer"
	case "subaccount_return":
		return "Returned from a sub-account", "Transfer"
	}
	words := strings.ReplaceAll(typ, "_", " ")
	if words == "" {
		return "Posting", "Posting"
	}
	words = strings.ToUpper(words[:1]) + words[1:]
	return words, words
}

// activityRows merges holds and postings created at or after since, newest first.
func activityRows(a activity, since, now time.Time) []activityRow {
	var rows []activityRow
	for _, h := range a.Holds {
		if !h.CreatedAt.Before(since) {
			rows = append(rows, holdRow(h, now))
		}
	}
	for _, p := range a.Transactions {
		if !p.CreatedAt.Before(since) {
			rows = append(rows, postingRow(p, now))
		}
	}
	slices.SortStableFunc(rows, func(x, y activityRow) int { return y.at.Compare(x.at) })
	return rows
}

// when is a time as the rows show it, in UTC: "Today, 17:04", "Yesterday, 11:12", "Dec 3, 14:22".
// shortcut: UTC for everyone (the page says so); use the viewer's time zone when the dashboard learns it.
func when(t, now time.Time) string {
	t, now = t.UTC(), now.UTC()
	sameDay := func(a, b time.Time) bool {
		ay, am, ad := a.Date()
		by, bm, bd := b.Date()
		return ay == by && am == bm && ad == bd
	}
	switch {
	case sameDay(t, now):
		return t.Format("Today, 15:04")
	case sameDay(t, now.AddDate(0, 0, -1)):
		return t.Format("Yesterday, 15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2, 15:04")
	}
	return t.Format("Jan 2 2006, 15:04")
}

// expiresIn says how long a hold has left.
func expiresIn(t, now time.Time) string {
	d := t.Sub(now)
	switch days := int(d.Hours() / 24); {
	case d <= 0:
		return "Expired"
	case days == 0:
		return "Expires within a day"
	case days == 1:
		return "Expires in 1 day"
	default:
		return fmt.Sprintf("Expires in %d days", days)
	}
}

// shown is a list's "Showing X of N"; atLeast says N may be short because the list was cut off.
func shown(x, n int, atLeast bool) string {
	if atLeast {
		return fmt.Sprintf("Showing %d of at least %d", x, n)
	}
	return fmt.Sprintf("Showing %d of %d", x, n)
}
