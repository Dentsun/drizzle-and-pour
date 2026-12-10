package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/a-h/templ"
)

// errNotFound makes a page the not-found page: the sub-account is unknown or not the customer's.
var errNotFound = errors.New("not found")

// subaccountHref is the page of one sub-account.
func subaccountHref(id string) string { return subaccountsPath + "/" + url.PathEscape(id) }

// subaccountState is the sub-account page's choices: where its list of postings starts. It is a transactionsState that
// lives at the sub-account's own path and has no filter.
func subaccountState(id string, q url.Values) transactionsState {
	st := parseTransactionsState(q)
	st.Filter, st.Path = "all", subaccountHref(id)
	if _, known := noticeText[q.Get("notice")]; known {
		st.Notice = q.Get("notice")
	}
	return st
}

type subaccountDetail struct {
	Sub      subaccount
	Currency string
	Activity transactionsPage
	// Notice is what the page says about the create that led here; NoticeOK is true when nothing went wrong.
	Notice   string
	NoticeOK bool
}

// subaccountView is one sub-account: its card, its balance, the holds it has on now and the postings that followed.
// accounts-api answers a sub-account that is not the customer's with a 404, and the page shows only that it is not there.
func (s *server) subaccountView(id string) pageView {
	return func(ctx context.Context, bearer string, who me, now time.Time, q url.Values) (templ.Component, error) {
		st := subaccountState(id, q)
		sub, err := s.api.subaccount(ctx, bearer, id)
		if err != nil {
			return nil, notFoundOr(err)
		}
		// Not notFoundOr: the sub-account is the customer's by now, so a refusal here (a cursor accounts-api does not know)
		// is an ordinary failure with a notice, not a missing page.
		act, err := s.api.subaccountActivity(ctx, bearer, id, activityQuery{Limit: transactionsPageSize, Cursor: st.Cursor})
		if err != nil {
			return nil, err
		}
		accountID, err := who.accountID()
		if err != nil {
			return nil, err
		}
		acct, err := s.api.account(ctx, bearer, accountID)
		if err != nil {
			return nil, err
		}
		return subaccountBody(subaccountDetail{Sub: sub, Currency: acct.Currency, Activity: newTransactionsPage(st, acct.Currency, act, now, map[string]string{sub.ID: sub.Name}), // its own transfers all name itself
			Notice: noticeText[st.Notice], NoticeOK: st.Notice == noticeCreated}), nil
	}
}

// notFoundOr is errNotFound for the refusals that say the sub-account is not the customer's to read (a malformed id is
// one too), and err otherwise.
func notFoundOr(err error) error {
	if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusForbidden) || isStatus(err, http.StatusBadRequest) {
		return errNotFound
	}
	return err
}
