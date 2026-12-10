package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"
)

const (
	shelfCap    = 6
	activityCap = 6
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

// since is where the activity range starts: midnight, in the zone of now, of today or of the day 7 or 30 days back.
// Postings are asked for by business date from the UTC day of that instant, and activityRows then cuts those made before
// it. A posting whose business date is the UTC day it was made on is never missed; a clearing posting carries the
// network's business date, which can be earlier than that day, and a range then lacks it.
func (s accountState) since(now time.Time) time.Time {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch s.Range {
	case "today":
		return day
	case "30d":
		return day.AddDate(0, 0, -30)
	}
	return day.AddDate(0, 0, -7)
}

type accountPage struct {
	State       accountState
	Currency    string
	Balance     balance         // the main account's, shown alone when Summary is nil
	Summary     *balanceSummary // nil when the summary could not be read: the strip then has no Total or Pending
	Shelf       []subaccount
	Now         time.Time
	Subaccounts int   // all of the account's, not only the shelf's
	SetAside    int64 // what the shelf's sub-accounts can spend
	Rows        []activityRow
	InRange     int
	RangeCut    bool    // more postings lie in the range than the one page the page reads
	Spark       []int64 // the main balance at the end of each of the last 14 days, oldest first; nil draws no sparkline
	Funds       fundsForm
	// ShowAddress is true in usdc_visible mode only; any other mode, or none, shows no address (fail closed).
	ShowAddress bool
	// Address is empty when it could not be loaded.
	Address string
}

// footNote is the count under the activity: exact when the range fits in the page read, else what the page covers.
func (p accountPage) footNote() string {
	if p.RangeCut {
		return fmt.Sprintf("Showing %d of the newest %d in this range", len(p.Rows), activityPageSize)
	}
	return shown(len(p.Rows), p.InRange)
}

func (p accountPage) shelfMeta() string {
	money := FormatMoney(p.SetAside, p.Currency)
	if len(p.Shelf) < p.Subaccounts {
		return fmt.Sprintf("%s set aside across the %d shown; %d sub-accounts in all. Separate from Available above.", money, len(p.Shelf), p.Subaccounts)
	}
	return fmt.Sprintf("%s set aside across %d. Separate from Available above.", money, p.Subaccounts)
}

// totalTip says what Total counts, with the number of sub-accounts the summary covers.
func totalTip(subaccounts int) string {
	switch subaccounts {
	case 0:
		return "Total is everything you hold in your main balance, including payments not cleared yet."
	case 1:
		return "Total is everything you hold across your main balance and 1 sub-account, including payments not cleared yet."
	}
	return fmt.Sprintf("Total is everything you hold across your main balance and %d sub-accounts, including payments not cleared yet.", subaccounts)
}

func (s *server) accountView(ctx context.Context, bearer string, who me, now time.Time, q url.Values) (templ.Component, error) {
	st := parseAccountState(q)
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	acct, err := s.api.account(ctx, bearer, id)
	if err != nil {
		return nil, err
	}
	// A failed summary must not take the page down, and must not leave a Total made of what is at hand: the strip shows the
	// main balance alone. A refused session still ends the page.
	var summary *balanceSummary
	switch sum, err := s.api.balanceSummary(ctx, bearer, id); {
	case err == nil:
		summary = &sum
	case isStatus(err, http.StatusUnauthorized):
		return nil, err
	default:
		slog.Warn("dashboard: balance summary failed", "err", err)
	}
	shelf, err := s.api.subaccounts(ctx, bearer, id, subaccountQuery{Sort: st.Sort}, shelfCap)
	if err != nil {
		return nil, err
	}
	since := st.since(now)
	act, err := s.api.activity(ctx, bearer, id, activityQuery{Limit: activityPageSize, From: since.UTC().Format(time.DateOnly)})
	if err != nil {
		return nil, err
	}

	p := accountPage{
		State: st, Now: now, Currency: acct.Currency, Balance: acct.balance, Summary: summary, Subaccounts: shelf.Counts.Total, SetAside: setAside(shelf.Rows), Shelf: shelf.Rows,
		Funds: fundsForm{Idem: uuid.NewString()}, ShowAddress: acct.Mode == "usdc_visible",
	}
	if p.ShowAddress {
		// A missing address must not take the balance down with it: the panel says it could not be loaded.
		if p.Address, err = s.api.depositAddress(ctx, bearer, id); err != nil {
			slog.Warn("dashboard: deposit address failed", "err", err)
		}
	}
	// The postings the page can show, in its order, name the transfers whose sub-accounts are not on the shelf.
	posts := slices.DeleteFunc(slices.Clone(act.Transactions), func(p posting) bool { return p.CreatedAt.Before(since) })
	if st.Order == "oldest" {
		slices.Reverse(posts)
	}
	rows := activityRows(act, since, now, s.subaccountNames(ctx, bearer, posts[:min(len(posts), activityCap)], shelf.Rows...))
	if st.Order == "oldest" {
		slices.Reverse(rows)
	}
	p.InRange, p.RangeCut = len(rows), act.NextCursor != ""
	p.Rows = rows[:min(len(rows), activityCap)]
	if p.Spark, err = s.spark(ctx, bearer, id, acct.Posted, now); err != nil {
		return nil, err
	}
	return accountBody(p), nil
}

// spark reads the last 14 days of the main account's postings for the hero's line. It is its own read, beside the range's,
// so the range keeps its exact from=. Only a refused session is an error: any other failure, or more postings than one
// page holds (a line from part of them would be wrong), draws no line and the page stays up.
// shortcut: a clearing posting whose business date is before the window but which was made inside it is missed, as in
// accountState.since; read by creation time if accounts-api gains that filter.
func (s *server) spark(ctx context.Context, bearer, id string, posted int64, now time.Time) ([]int64, error) {
	act, err := s.api.activity(ctx, bearer, id, activityQuery{Limit: activityPageSize, From: sparkFrom(now).UTC().Format(time.DateOnly)})
	switch {
	case isStatus(err, http.StatusUnauthorized):
		return nil, err
	case err != nil:
		slog.Warn("dashboard: sparkline read failed", "err", err)
		return nil, nil
	case act.NextCursor != "":
		return nil, nil
	}
	return dailyPosted(posted, act.Transactions, now), nil
}
