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
	subaccountStep = 20  // rows per "Show more"
	maxSearchRunes = 100 // a sub-account name is at most 100 characters
)

// subaccountsState is what the sub-accounts page's controls choose.
type subaccountsState struct {
	Filter, Q, Sort string
	Show            int
}

func parseSubaccountsState(q url.Values) subaccountsState {
	show, _ := strconv.Atoi(q.Get("show"))
	show = min(max(show/subaccountStep*subaccountStep, subaccountStep), subaccountPageSize*maxSubaccountPages)
	search := []rune(strings.TrimSpace(q.Get("q")))
	return subaccountsState{
		Filter: oneOf(q, "filter", "all", "active", "frozen"),
		Q:      string(search[:min(len(search), maxSearchRunes)]),
		Sort:   oneOf(q, "sort", "newest", "balance"),
		Show:   show,
	}
}

func (s subaccountsState) url() string {
	return link(subaccountsPath, "filter", s.Filter, "q", s.Q, "sort", s.Sort, "show", strconv.Itoa(s.Show))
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
	Cut                   bool
	Rows                  []subaccount
	Matched               int
	Move                  moveForm
}

func (p subaccountsPage) setAsideNote() string {
	if p.Cut {
		return fmt.Sprintf("Across the newest %d sub-accounts; the total may be higher. Each balance below is what that sub-account can spend now.", p.Total)
	}
	return fmt.Sprintf("Across %d sub-accounts. Each balance below is what that sub-account can spend now.", p.Total)
}

// shortcut: counts, filter, search, sort and paging run here over the at most 200 sub-accounts the page reads; move them
// into accounts-api's list query when an account has more.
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
	subs, cut, err := s.api.subaccounts(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	p := subaccountsPage{State: st, Currency: acct.Currency, SetAside: setAside(subs), Total: len(subs), Cut: cut,
		Move: moveForm{Idem: uuid.NewString(), Currency: acct.Currency, Options: movable(subs)}}
	needle := strings.ToLower(st.Q)
	var match []subaccount
	for _, a := range subs {
		switch a.Status {
		case "active":
			p.Active++
		case "frozen":
			p.Frozen++
		}
		if (st.Filter == "all" || a.Status == st.Filter) && strings.Contains(strings.ToLower(a.Name), needle) {
			match = append(match, a)
		}
	}
	if st.Sort == "balance" {
		sortByAvailable(match)
	}
	p.Matched = len(match)
	p.Rows = match[:min(len(match), st.Show)]
	return subaccountsBody(p), nil
}
