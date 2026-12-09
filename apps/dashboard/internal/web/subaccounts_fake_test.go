package web_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// listSubaccounts answers the list route the way accounts-api does, from the account's whole list in fakeAccounts.subaccounts[""]
// (newest first): the status filter, the name search, the recent and active sorts, the counts and an offset cursor.
func (f *fakeAccounts) listSubaccounts(q url.Values) string {
	var all struct {
		Subaccounts []json.RawMessage `json:"subaccounts"`
	}
	if err := json.Unmarshal([]byte(f.subaccounts[""]), &all); err != nil {
		panic(err)
	}
	type row struct {
		raw            json.RawMessage
		Name, Status   string
		LastUsedAt     string `json:"last_used_at"`
		Transactions7d int64  `json:"transactions_7d"`
	}
	var rows []row
	counts := map[string]int{}
	for _, raw := range all.Subaccounts {
		r := row{raw: raw}
		if err := json.Unmarshal(raw, &r); err != nil {
			panic(err)
		}
		counts["total"]++
		counts[r.Status]++
		if (q.Get("status") == "" || r.Status == q.Get("status")) && strings.Contains(strings.ToLower(r.Name), strings.ToLower(q.Get("q"))) {
			rows = append(rows, r)
		}
	}
	switch q.Get("sort") {
	case "recent": // RFC 3339 times in one zone order as text; never used (empty) goes last
		slices.SortStableFunc(rows, func(a, b row) int {
			switch {
			case a.LastUsedAt == b.LastUsedAt:
				return 0
			case a.LastUsedAt == "" || (b.LastUsedAt != "" && a.LastUsedAt < b.LastUsedAt):
				return 1
			}
			return -1
		})
	case "active":
		slices.SortStableFunc(rows, func(a, b row) int { return int(b.Transactions7d - a.Transactions7d) })
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil {
		limit = 50
	}
	start := 0
	if c := q.Get("cursor"); c != "" {
		start, _ = strconv.Atoi(strings.TrimPrefix(c, "after-"))
	}
	end := min(start+limit, len(rows))
	page := make([]json.RawMessage, 0, limit)
	for _, r := range rows[min(start, end):end] {
		page = append(page, r.raw)
	}
	next := ""
	if end < len(rows) {
		next = fmt.Sprintf(`,"next_cursor":"after-%d"`, end)
	}
	body, _ := json.Marshal(page)
	return fmt.Sprintf(`{"subaccounts":%s,"matched":%d,"counts":{"total":%d,"active":%d,"frozen":%d}%s}`,
		body, len(rows), counts["total"], counts["active"], counts["frozen"], next)
}

// subaccountCalls are the list calls the dashboard has made, as request URIs.
func (f *fakeAccounts) subaccountCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.Contains(c, "/sub-accounts?") && strings.HasPrefix(c, "GET ") {
			out = append(out, strings.TrimPrefix(c, "GET "))
		}
	}
	return out
}
