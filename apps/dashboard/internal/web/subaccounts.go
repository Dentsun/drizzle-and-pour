package web

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/google/uuid"
)

const (
	subaccountStep    = 20  // rows per "Show more"
	maxSubaccountShow = 500 // rows one render reads: more than this, search or filter instead
	maxSearchRunes    = 100 // a sub-account name is at most 100 characters
)

// subaccountsState is what the sub-accounts page's controls choose.
type subaccountsState struct {
	Filter, Q, Sort string
	Show            int
}

func parseSubaccountsState(q url.Values) subaccountsState {
	show, _ := strconv.Atoi(q.Get("show"))
	show = min(max(show/subaccountStep*subaccountStep, subaccountStep), maxSubaccountShow)
	search := []rune(strings.TrimSpace(q.Get("q")))
	return subaccountsState{
		Filter: oneOf(q, "filter", "all", "active", "frozen"),
		Q:      string(search[:min(len(search), maxSearchRunes)]),
		Sort:   oneOf(q, "sort", "newest", "recent", "active"),
		Show:   show,
	}
}

func (s subaccountsState) url() string {
	return link(subaccountsPath, "filter", s.Filter, "q", s.Q, "sort", s.Sort, "show", strconv.Itoa(s.Show))
}

// query is the list route's filter, search and sort for this state.
func (s subaccountsState) query() subaccountQuery {
	qy := subaccountQuery{Q: s.Q, Sort: s.Sort}
	if s.Filter != "all" {
		qy.Status = s.Filter
	}
	return qy
}

func (s subaccountsState) withFilter(v string) string {
	s.Filter, s.Show = v, subaccountStep
	return s.url()
}
func (s subaccountsState) withSort(v string) string { s.Sort = v; return s.url() }
func (s subaccountsState) showMore() string         { s.Show += subaccountStep; return s.url() }

type subaccountsPage struct {
	State                 subaccountsState
	Currency              string
	SetAside              int64
	Total, Active, Frozen int
	// Partial is true when SetAside sums only the rows below: there are more sub-accounts than rows read, or a filter or
	// search left some out. Balances live in the ledger, so accounts-api cannot total them over the whole account.
	Partial bool
	Rows    []subaccount
	Matched int
	Move    moveForm
}

func (p subaccountsPage) setAsideNote() string {
	if p.Partial {
		return fmt.Sprintf("Across the %d sub-accounts shown below; the total may be higher. Each balance below is what that sub-account can spend now.", len(p.Rows))
	}
	return fmt.Sprintf("Across %d sub-accounts. Each balance below is what that sub-account can spend now.", p.Total)
}

func (s *server) subaccountsView(ctx context.Context, bearer string, who me, q url.Values) (templ.Component, error) {
	st := parseSubaccountsState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	list, err := s.api.subaccounts(ctx, bearer, id, st.query(), st.Show)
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
		Partial: list.More || list.Matched < list.Counts.Total,
		Rows:    list.Rows, Matched: list.Matched,
		Move: moveForm{Idem: uuid.NewString(), Currency: acct.Currency, Options: options},
	}), nil
}
