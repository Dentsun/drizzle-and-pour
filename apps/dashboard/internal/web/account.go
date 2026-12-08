package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"
)

const (
	shelfCap    = 6
	activityCap = 6
	// shortcut: the account page reads at most this many pages of postings to fill its range, so a very busy account
	// shows "at least" counts; ask accounts-api for a date-range filter when that happens in practice.
	maxActivityPages = 5
)

// accountState is what the account page's controls choose: the shelf's sort, the activity range and its order.
type accountState struct{ Sort, Range, Order string }

func parseAccountState(q url.Values) accountState {
	return accountState{
		Sort:  oneOf(q, "sort", "newest", "recent", "active"),
		Range: oneOf(q, "range", "7d", "today", "30d"),
		Order: oneOf(q, "order", "newest", "oldest"),
	}
}

func (s accountState) url() string {
	return link(accountPath, "sort", s.Sort, "range", s.Range, "order", s.Order)
}

func (s accountState) withSort(v string) string  { s.Sort = v; return s.url() }
func (s accountState) withRange(v string) string { s.Range = v; return s.url() }

func (s accountState) flipOrder() string {
	s.Order = map[string]string{"newest": "oldest", "oldest": "newest"}[s.Order]
	return s.url()
}

// since is where the activity range starts: midnight UTC today, or 7 or 30 days back.
func (s accountState) since(now time.Time) time.Time {
	now = now.UTC()
	switch s.Range {
	case "today":
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	case "30d":
		return now.AddDate(0, 0, -30)
	}
	return now.AddDate(0, 0, -7)
}

type accountPage struct {
	State       accountState
	Currency    string
	Balance     balance
	Shelf       []subaccount
	Now         time.Time
	Subaccounts int   // all of the account's, not only the shelf's
	SetAside    int64 // what the shelf's sub-accounts can spend
	Rows        []activityRow
	InRange     int
	RangeCut    bool
	Funds       fundsForm
	// ShowAddress is true in usdc_visible mode only; any other mode, or none, shows no address (fail closed).
	ShowAddress bool
	// Address is empty when it could not be loaded.
	Address string
}

func (p accountPage) shelfMeta() string {
	money := FormatMoney(p.SetAside, p.Currency)
	if len(p.Shelf) < p.Subaccounts {
		return fmt.Sprintf("%s set aside across the %d shown; %d sub-accounts in all. Separate from Available above.", money, len(p.Shelf), p.Subaccounts)
	}
	return fmt.Sprintf("%s set aside across %d. Separate from Available above.", money, p.Subaccounts)
}

func (s *server) accountView(ctx context.Context, bearer string, who me, q url.Values) (templ.Component, error) {
	st := parseAccountState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	shelf, err := s.api.subaccounts(ctx, bearer, id, subaccountQuery{Sort: st.Sort}, shelfCap)
	if err != nil {
		return nil, err
	}
	now := s.now()
	since := st.since(now)
	act, rangeCut, err := s.api.activity(ctx, bearer, id, since, maxActivityPages)
	if err != nil {
		return nil, err
	}

	p := accountPage{
		State: st, Now: now, Currency: acct.Currency, Balance: acct.balance, Subaccounts: shelf.Counts.Total, SetAside: setAside(shelf.Rows), Shelf: shelf.Rows,
		Funds: fundsForm{Idem: uuid.NewString()}, ShowAddress: acct.Mode == "usdc_visible",
	}
	if p.ShowAddress {
		// A missing address must not take the balance down with it: the panel says it could not be loaded.
		if p.Address, err = s.api.depositAddress(ctx, bearer, id); err != nil {
			slog.Warn("dashboard: deposit address failed", "err", err)
		}
	}
	rows := activityRows(act, since, now)
	if st.Order == "oldest" {
		slices.Reverse(rows)
	}
	p.InRange, p.RangeCut = len(rows), rangeCut
	p.Rows = rows[:min(len(rows), activityCap)]
	return accountBody(p), nil
}
