package web

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"
)

const (
	subaccountPageSize = 20  // rows per page
	maxSearchRunes     = 100 // a sub-account name is at most 100 characters
	maxCursorLen       = 512 // longer than any cursor accounts-api issues; a longer one is not forwarded
)

// subaccountsState is what the sub-accounts page's controls choose.
type subaccountsState struct {
	Filter, Q, Sort string
	Cursor          string // where this page starts; "" is the first page
}

func parseSubaccountsState(q url.Values) subaccountsState {
	cursor := q.Get("cursor")
	if len(cursor) > maxCursorLen {
		cursor = ""
	}
	search := []rune(strings.TrimSpace(q.Get("q")))
	return subaccountsState{
		Filter: oneOf(q, "filter", "all", "active", "frozen"),
		Q:      string(search[:min(len(search), maxSearchRunes)]),
		Sort:   oneOf(q, "sort", "newest", "recent", "active"),
		Cursor: cursor,
	}
}

func (s subaccountsState) url() string {
	return link(subaccountsPath, "filter", s.Filter, "q", s.Q, "sort", s.Sort, "cursor", s.Cursor)
}

// query is the list route's filter, search and sort for this state.
func (s subaccountsState) query() subaccountQuery {
	qy := subaccountQuery{Q: s.Q, Sort: s.Sort, Cursor: s.Cursor}
	if s.Filter != "all" {
		qy.Status = s.Filter
	}
	return qy
}

func (s subaccountsState) withFilter(v string) string {
	s.Filter, s.Cursor = v, ""
	return s.url()
}
func (s subaccountsState) withSort(v string) string { s.Sort, s.Cursor = v, ""; return s.url() }

// atCursor is the link to the page that starts at cursor.
func (s subaccountsState) atCursor(cursor string) string { s.Cursor = cursor; return s.url() }

type subaccountsPage struct {
	State                 subaccountsState
	Currency              string
	SetAside              int64
	Total, Active, Frozen int
	// Partial is true when SetAside sums only the rows below: there are more sub-accounts than this page, or a filter or
	// search left some out. Balances live in the ledger, so accounts-api cannot total them over the whole account.
	Partial bool
	Rows    []subaccount
	Matched int
	Next    string // the cursor of the next page; "" on the last
	Move    moveForm
}

// footNote is the count under the list; on a later page it says so, since the rows are not the first ones.
func (p subaccountsPage) footNote() string {
	if p.State.Cursor == "" {
		return shown(len(p.Rows), p.Matched)
	}
	return fmt.Sprintf("%d sub-accounts on this page; %d match in all", len(p.Rows), p.Matched)
}

func (p subaccountsPage) setAsideNote() string {
	if p.Partial {
		return fmt.Sprintf("Across the %d sub-accounts shown below; the total may be higher. Each balance below is what that sub-account can spend now.", len(p.Rows))
	}
	return fmt.Sprintf("Across %d sub-accounts. Each balance below is what that sub-account can spend now.", p.Total)
}

func (s *server) subaccountsView(ctx context.Context, bearer string, who me, _ time.Time, q url.Values) (templ.Component, error) {
	st := parseSubaccountsState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	list, err := s.api.subaccounts(ctx, bearer, id, st.query(), subaccountPageSize)
	if err != nil {
		return nil, err
	}
	options, err := s.api.movableSubaccounts(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	return subaccountsBody(subaccountsPage{
		State: st, Currency: acct.Currency, SetAside: setAside(list.Rows),
		Total: list.Counts.Total, Active: list.Counts.Active, Frozen: list.Counts.Frozen,
		Partial: len(list.Rows) < list.Counts.Total,
		Rows:    list.Rows, Matched: list.Matched, Next: list.Next,
		Move: moveForm{Idem: uuid.NewString(), Currency: acct.Currency, Options: options},
	}), nil
}
