package web

import (
	"context"
	"net/url"
	"slices"
	"time"

	"github.com/a-h/templ"
)

// transactionsPageSize is the postings one Transactions page reads and shows.
const transactionsPageSize = 50

// transactionsState is the transactions page's choices: the filter (all, hold for holds only, done for postings only
// or refunds) and the cursor where this page of postings starts ("" is the newest).
type transactionsState struct{ Filter, Cursor string }

func parseTransactionsState(q url.Values) transactionsState {
	cursor := q.Get("cursor")
	if len(cursor) > maxCursorLen {
		cursor = ""
	}
	return transactionsState{Filter: oneOf(q, "filter", "all", "hold", "done", "refunds"), Cursor: cursor}
}

func (s transactionsState) url() string {
	return link(transactionsPath, "filter", s.Filter, "cursor", s.Cursor)
}
func (s transactionsState) with(v string) string { s.Filter, s.Cursor = v, ""; return s.url() }

// atCursor is the link to the page that starts at cursor.
func (s transactionsState) atCursor(cursor string) string { s.Cursor = cursor; return s.url() }

func (s transactionsState) shows(v ...string) bool {
	return s.Filter == "all" || slices.Contains(v, s.Filter)
}

type transactionsPage struct {
	State       transactionsState
	Currency    string
	Holds, Done []activityRow
	Next        string // the cursor of the older postings; "" on the last page
}

// emptyDone is what an empty list of postings says: a filter applies to the page's rows, so an empty one may have older
// matches behind Show more.
func (p transactionsPage) emptyDone() string {
	if p.Next != "" {
		return "None on this page. Show more looks further back."
	}
	return "Nothing here yet."
}

func (s *server) transactionsView(ctx context.Context, bearer string, who me, q url.Values) (templ.Component, error) {
	st := parseTransactionsState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	act, err := s.api.activity(ctx, bearer, id, activityQuery{Limit: transactionsPageSize, Cursor: st.Cursor})
	if err != nil {
		return nil, err
	}
	now := s.now()
	p := transactionsPage{State: st, Currency: acct.Currency, Next: act.NextCursor}
	// accounts-api sends the active holds with the first page only, so a later page has none to show.
	if st.shows("hold") && st.Cursor == "" {
		p.Holds = activityRows(activity{Holds: act.Holds}, time.Time{}, now)
	}
	if st.shows("done", "refunds") {
		var postings []posting
		for _, t := range act.Transactions {
			if st.Filter != "refunds" || t.Type == "refund" {
				postings = append(postings, t)
			}
		}
		p.Done = activityRows(activity{Transactions: postings}, time.Time{}, now)
	}
	return transactionsBody(p), nil
}
