//go:build integration

package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

// seedSubaccounts inserts n active sub-accounts named "Sub 001".. straight into the table, oldest first. They have no ledger
// account, so listing them makes no ledger read. It returns their IDs, oldest first.
func (e *env) seedSubaccounts(t *testing.T, c customer, n int) []uuid.UUID {
	t.Helper()
	rows, err := e.db.Owner.Query(t.Context(), `
		insert into subaccounts (account_id, name, reference, status, per_txn_limit_minor, daily_limit_minor, create_fingerprint)
		select $1, 'Sub ' || lpad(i::text, 3, '0'), 'ref-' || i, 'active', 1000, 1000, '\x00'::bytea from generate_series(1, $2::int) i order by i
		returning id`, c.AccountID, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func (e *env) setSubaccountFields(t *testing.T, id uuid.UUID, name, status string) {
	t.Helper()
	if _, err := e.db.Owner.Exec(t.Context(), "update subaccounts set name = $2, status = $3 where id = $1", id, name, status); err != nil {
		t.Fatal(err)
	}
}

func (e *env) seedActivityFor(t *testing.T, id uuid.UUID, day string, transactions int, lastUsed time.Time) {
	t.Helper()
	if _, err := e.db.Owner.Exec(t.Context(),
		"insert into subaccount_activity (subaccount_id, day, transactions, last_used_at) values ($1, $2::date, $3, $4)", id, day, transactions, lastUsed); err != nil {
		t.Fatal(err)
	}
}

func (e *env) listSubaccountsPage(t *testing.T, c customer, query string) api.SubaccountList {
	t.Helper()
	var got api.SubaccountList
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", subaccountsPath(c)+query, c.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// walkSubaccounts follows next_cursor from the first page to the last and returns every ID in the order served.
func (e *env) walkSubaccounts(t *testing.T, c customer, query string) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	cursor := ""
	for range 100 {
		q := query
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		page := e.listSubaccountsPage(t, c, q)
		for _, s := range page.Subaccounts {
			ids = append(ids, s.Id)
		}
		if page.NextCursor == nil {
			return ids
		}
		cursor = *page.NextCursor
	}
	t.Fatal("the cursor never ended")
	return nil
}

// sortedIDs orders ids by key descending, ties newest (highest ID) first.
func sortedIDs(ids []uuid.UUID, key func(uuid.UUID) int64) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int {
		if d := key(b) - key(a); d != 0 {
			return int(d)
		}
		return strings.Compare(b.String(), a.String())
	})
	return out
}

func TestSubaccounts_CursorPagesEveryRowOnce(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	ids := e.seedSubaccounts(t, c, 250)
	lastUsed, week := map[uuid.UUID]int64{}, map[uuid.UUID]int64{}
	for i, id := range ids {
		if i%3 != 0 { // two in three have card activity inside the week; the rest have none
			used := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Add(time.Duration(i%40) * time.Minute) // many ties
			e.seedActivityFor(t, id, "2026-12-04", i%5+1, used)
			lastUsed[id], week[id] = used.UnixNano(), int64(i%5+1)
		} else {
			lastUsed[id] = -1 // never used sorts last
		}
	}
	for _, tc := range []struct {
		sort string
		key  func(uuid.UUID) int64
	}{
		{"newest", func(uuid.UUID) int64 { return 0 }},
		{"recent", func(id uuid.UUID) int64 { return lastUsed[id] }},
		{"active", func(id uuid.UUID) int64 { return week[id] }},
	} {
		want := sortedIDs(ids, tc.key)
		for _, limit := range []int{100, 33} {
			got := e.walkSubaccounts(t, c, fmt.Sprintf("?sort=%s&limit=%d", tc.sort, limit))
			if !slices.Equal(got, want) {
				t.Errorf("sort=%s limit=%d: served %d rows in a different order than the %d expected; every row must come once, in order", tc.sort, limit, len(got), len(want))
			}
		}
	}
}

func TestSubaccounts_OldUUIDCursorStillPagesNewestFirst(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	ids := e.seedSubaccounts(t, c, 5)
	got := e.listSubaccountsPage(t, c, "?limit=2&cursor="+ids[3].String()) // the cursor the old API issued: the last ID seen
	if len(got.Subaccounts) != 2 || got.Subaccounts[0].Id != ids[2] || got.Subaccounts[1].Id != ids[1] || got.NextCursor == nil {
		t.Errorf("page after %s = %+v, want the two next-older sub-accounts and a cursor", ids[3], got)
	}
}

func TestSubaccounts_FilterAndSortRunOnTheServer(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	ids := e.seedSubaccounts(t, c, 6)
	for i, spec := range [][2]string{
		{"Shopping agent", "active"}, {"NFT collector", "frozen"}, {"Ads AGENT", "active"},
		{"50% off bot", "active"}, {"under_score", "frozen"}, {"Closed one", "closed"},
	} {
		e.setSubaccountFields(t, ids[i], spec[0], spec[1])
	}
	names := func(query string) []string {
		var out []string
		for _, s := range e.listSubaccountsPage(t, c, query).Subaccounts {
			out = append(out, s.Name)
		}
		return out
	}
	if got, want := names("?status=frozen"), []string{"under_score", "NFT collector"}; !slices.Equal(got, want) {
		t.Errorf("status=frozen = %v, want %v", got, want)
	}
	if got, want := names("?q=agent"), []string{"Ads AGENT", "Shopping agent"}; !slices.Equal(got, want) {
		t.Errorf("q=agent = %v, want a case-insensitive match, newest first: %v", got, want)
	}
	if got, want := names("?q=agent&status=frozen"), []string{}; !slices.Equal(got, want) {
		t.Errorf("q=agent&status=frozen = %v, want none", got)
	}
	// % and _ are text in a search, not wildcards.
	if got, want := names("?q=%25"), []string{"50% off bot"}; !slices.Equal(got, want) {
		t.Errorf("q=%%25 = %v, want %v", got, want)
	}
	if got, want := names("?q=_"), []string{"under_score"}; !slices.Equal(got, want) {
		t.Errorf("q=_ = %v, want %v", got, want)
	}

	page := e.listSubaccountsPage(t, c, "?status=active&q=agent&limit=1")
	if page.Matched != 2 || page.Counts.Total != 6 || page.Counts.Active != 3 || page.Counts.Frozen != 2 || page.NextCursor == nil {
		t.Errorf("counts = %+v matched = %d next = %v, want 3 of 6 active, 2 frozen, 2 matching and a next page", page.Counts, page.Matched, page.NextCursor)
	}

	e.seedActivityFor(t, ids[0], "2026-12-04", 1, time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	e.seedActivityFor(t, ids[2], "2026-12-03", 9, time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	e.seedActivityFor(t, ids[3], "2026-11-01", 50, time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)) // outside the seven days
	if got, want := names("?sort=recent&limit=3"), []string{"Shopping agent", "Ads AGENT", "50% off bot"}; !slices.Equal(got, want) {
		t.Errorf("sort=recent = %v, want the most recently used first, then never-used ones: %v", got, want)
	}
	if got, want := names("?sort=active&limit=3"), []string{"Ads AGENT", "Shopping agent", "Closed one"}; !slices.Equal(got, want) {
		t.Errorf("sort=active = %v, want the busiest week first: %v", got, want)
	}
}

func TestSubaccounts_BadCursorIsBadRequest(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.seedSubaccounts(t, c, 3)
	recent := e.listSubaccountsPage(t, c, "?sort=recent&limit=1")
	if recent.NextCursor == nil {
		t.Fatal("no cursor to reuse")
	}
	forged := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, query := range map[string]string{
		"not base64 or a UUID":       "?cursor=nope",
		"base64 of something else":   "?cursor=" + forged("hello"),
		"a bad ID inside":            "?sort=recent&cursor=" + forged(`{"s":"recent","id":"x"}`),
		"a bad time inside":          "?sort=recent&cursor=" + forged(`{"s":"recent","t":"yesterday","id":"`+uuid.NewString()+`"}`),
		"another sort's cursor":      "?sort=active&cursor=" + *recent.NextCursor,
		"a sort cursor without sort": "?cursor=" + *recent.NextCursor,
		"an old cursor with a sort":  "?sort=recent&cursor=" + uuid.NewString(),
		"unknown sort":               "?sort=oldest",
		"balance is the ledger's":    "?sort=balance",
		"unknown status":             "?status=zombie",
		"search too long":            "?q=" + strings.Repeat("a", 101),
	} {
		if status, body, err := e.do("GET", subaccountsPath(c)+query, c.Token, "", ""); err != nil || status != http.StatusBadRequest {
			t.Errorf("%s: %d %s (%v), want 400", name, status, body, err)
		}
	}
}
