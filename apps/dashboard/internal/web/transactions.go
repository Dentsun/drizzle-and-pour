package web

import (
	"context"
	"net/url"
	"slices"
	"time"

	"github.com/a-h/templ"
)

// transactionsState is the transactions page's filter: all, hold (holds only), done (postings only) or refunds.
type transactionsState struct{ Filter string }

func parseTransactionsState(q url.Values) transactionsState {
	return transactionsState{Filter: oneOf(q, "filter", "all", "hold", "done", "refunds")}
}

func (s transactionsState) url() string          { return link(transactionsPath, "filter", s.Filter) }
func (s transactionsState) with(v string) string { s.Filter = v; return s.url() }
func (s transactionsState) shows(v ...string) bool {
	return s.Filter == "all" || slices.Contains(v, s.Filter)
}

type transactionsPage struct {
	State       transactionsState
	Currency    string
	Holds, Done []activityRow
	Cut         bool
}

// shortcut: one page of 200 postings and no paging; add "Show more" over next_cursor when an account outgrows it.
func (s *server) transactionsView(ctx context.Context, bearer string, who me, q url.Values) (templ.Component, string, error) {
	st := parseTransactionsState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, st.url(), err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, st.url(), err
	}
	act, cut, err := s.api.activity(ctx, bearer, id, time.Time{}, 1)
	if err != nil {
		return nil, st.url(), err
	}
	now := s.now()
	p := transactionsPage{State: st, Currency: acct.Currency, Cut: cut}
	if st.shows("hold") {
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
	return transactionsBody(p), st.url(), nil
}
