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
// Path is where the list lives when it is not the Transactions page: a sub-account's page, which has no filter. Notice is the
// code of the notice that page shows (see noticeText); it stays in the page's own URL, so a poll does not drop it, and in no link.
type transactionsState struct{ Filter, Cursor, Path, Notice string }

func parseTransactionsState(q url.Values) transactionsState {
	cursor := q.Get("cursor")
	if len(cursor) > maxCursorLen {
		cursor = ""
	}
	return transactionsState{Filter: oneOf(q, "filter", "all", "hold", "done", "refunds"), Cursor: cursor}
}

func (s transactionsState) url() string {
	if s.Path != "" {
		return link(s.Path, "cursor", s.Cursor, "notice", s.Notice)
	}
	return link(transactionsPath, "filter", s.Filter, "cursor", s.Cursor)
}
func (s transactionsState) with(v string) string { s.Filter, s.Cursor = v, ""; return s.url() }

// atCursor is the link to the page that starts at cursor.
func (s transactionsState) atCursor(cursor string) string {
	s.Cursor, s.Notice = cursor, ""
	return s.url()
}

func (s transactionsState) shows(v ...string) bool {
	return s.Filter == "all" || slices.Contains(v, s.Filter)
}

type transactionsPage struct {
	State       transactionsState
	Currency    string
	Holds, Done []activityRow
	Next        string // the cursor of the older postings; "" on the last page
	Zone        string // the time zone the rows' times are in
}

// emptyDone is what an empty list of postings says: a filter applies to the page's rows, so an empty one may have older
// matches behind Show more.
func (p transactionsPage) emptyDone() string {
	if p.Next != "" {
		return "None on this page. Show more looks further back."
	}
	return "Nothing here yet."
}

// showsHolds is whether the page has a panel of holds: accounts-api sends the active holds with the first page only.
func (p transactionsPage) showsHolds() bool { return p.State.shows("hold") && p.State.Cursor == "" }

// newTransactionsPage is the page for one page of act: the filter picks the holds, the postings or the refunds among them.
func newTransactionsPage(st transactionsState, currency string, act activity, now time.Time, names map[string]string) transactionsPage {
	p := transactionsPage{State: st, Currency: currency, Next: act.NextCursor, Zone: now.Location().String()}
	if p.showsHolds() {
		p.Holds = activityRows(activity{Holds: act.Holds}, time.Time{}, now, nil)
	}
	if st.shows("done", "refunds") {
		var postings []posting
		for _, t := range act.Transactions {
			if st.Filter != "refunds" || t.Type == "refund" {
				postings = append(postings, t)
			}
		}
		p.Done = activityRows(activity{Transactions: postings}, time.Time{}, now, names)
	}
	return p
}

func (s *server) transactionsView(ctx context.Context, bearer string, who me, now time.Time, q url.Values) (templ.Component, error) {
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
	var shown []posting // the Refunds filter and the holds-only one show no transfer
	if st.shows("done") {
		shown = act.Transactions
	}
	return transactionsBody(newTransactionsPage(st, acct.Currency, act, now, s.subaccountNames(ctx, bearer, shown))), nil
}
