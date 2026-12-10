package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	newSubaccountPath = "/sub-accounts/new"
	maxSubaccountName = 100
	badSubaccountName = "Use a name of 1 to 100 characters."
	badLimit          = "A spending limit is an amount from $0.01 to $1,000,000.00, such as 500 or 500.50. Leave it empty for the default."
)

// The notice codes the sub-account page takes in ?notice=. The page says what each means; free text never travels in the URL.
const (
	noticeCreated         = "created"
	noticeMoveNoFunds     = "move_no_funds"
	noticeMoveRefused     = "move_refused"
	noticeMoveUnconfirmed = "move_unconfirmed"
)

var noticeText = map[string]string{
	noticeCreated:         "Created. The sub-account has a card.",
	noticeMoveNoFunds:     "The sub-account is created with a card, but the opening amount was not moved: there is not that much available in your main balance (insufficient_funds). Add funds, then use Move money on Sub-accounts.",
	noticeMoveRefused:     "The sub-account is created with a card, but accounts-api refused the opening amount. Use Move money on Sub-accounts to move it.",
	noticeMoveUnconfirmed: "The sub-account is created with a card, but Drizzle did not confirm the opening amount. Check the balance below before you use Move money on Sub-accounts.",
}

// newSubaccountPage is the New sub-account form with the key it was rendered with and what the customer typed. Amount and the
// two limits are dollars as typed; empty means no opening amount and the default limit.
type newSubaccountPage struct {
	Idem, Name, Amount, PerTxn, Daily, Error string
}

// newSubaccountForm draws the form with a fresh key. It is a page of its own that never polls, so the key outlives the typing.
func (s *server) newSubaccountForm(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	switch {
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
	case err != nil:
		slog.Warn("dashboard: new sub-account form failed", "method", r.Method, "path", r.URL.Path, "err", err)
		render(w, r, appShell("New sub-account", subaccountsPath, "", notice(failureNotice(err))))
	default:
		render(w, r, appShell("New sub-account", subaccountsPath, who.name(), newSubaccountBody(newSubaccountPage{Idem: uuid.NewString()})))
	}
}

// createSubaccount makes the sub-account, then moves the opening amount to it. The form's key derives the calls' keys:
// subacct:<idem> is the create's reference (accounts-api keys a create on it, and the same reference with the same body returns
// the stored sub-account), subacct-move:<idem> is the move's Idempotency-Key. So a double click, a retry or two tabs make one
// sub-account and one move. accounts-api issues the card with the sub-account, so no call of its own, and no key, goes to
// the card: replacing a card closes the one just issued (ADR 0125).
//
// Once the sub-account exists the reply is a 303 to its page, with a notice saying how the move went: a refused or
// unconfirmed move leaves the sub-account in place.
func (s *server) createSubaccount(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	idem := r.PostFormValue("idem")
	if uuid.Validate(idem) != nil {
		http.Error(w, "This form has no valid key. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	p := newSubaccountPage{Idem: idem, Name: strings.TrimSpace(r.PostFormValue("name")), Amount: strings.TrimSpace(r.PostFormValue("amount")),
		PerTxn: strings.TrimSpace(r.PostFormValue("per_txn_limit")), Daily: strings.TrimSpace(r.PostFormValue("daily_limit"))}
	in, opening, problem := p.parse()
	if problem != "" {
		p.Error = problem
		s.newSubaccountReply(w, r, c.Value, p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	var accountID string
	if err == nil {
		accountID, err = who.accountID()
	}
	var id string
	if err == nil {
		id, err = s.api.createSubaccount(ctx, c.Value, accountID, "subacct:"+idem, in)
	}
	if err == nil && uuid.Validate(id) != nil {
		err = errors.New("accounts-api: the new sub-account has no valid ID")
	}
	var refused *apiError
	switch {
	case err == nil:
		s.finishCreate(w, r, c.Value, id, idem, opening)
		return
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	case reasonOf(err) == "idempotency_conflict":
		// The reference already made a sub-account with other details; a new key lets the next submit make a new one.
		p.Idem = uuid.NewString()
		p.Error = "This form was already sent with other details, so nothing new was created. Check Sub-accounts before you create another."
	case errors.As(err, &refused) && refused.status/100 == 4:
		// A refusal creates nothing, so the same key can carry a corrected form.
		p.Error = "accounts-api refused the sub-account (" + refused.reason + ")."
	default:
		slog.Warn("dashboard: create sub-account failed", "method", r.Method, "path", r.URL.Path, "err", err)
		p.Error = "Drizzle did not confirm the sub-account. Send the same form again: it never creates the same sub-account twice."
	}
	s.newSubaccountReply(w, r, c.Value, p)
}

// finishCreate moves the opening amount, if any, under its own key and sends the browser to the sub-account's page.
func (s *server) finishCreate(w http.ResponseWriter, r *http.Request, bearer, id, idem string, opening int64) {
	code := noticeCreated
	if opening > 0 {
		// Its own budget: the create may have used most of the first.
		ctx, cancel := context.WithTimeout(r.Context(), callBudget)
		defer cancel()
		err := s.api.moveMoney(ctx, bearer, "subacct-move:"+idem, id, moveRoutes["to"], opening)
		var refused *apiError
		switch {
		case err == nil:
		case isStatus(err, http.StatusUnauthorized):
			setSession(w, r, "", -1)
			toLogin(w, r)
			return
		case reasonOf(err) == "insufficient_funds":
			code = noticeMoveNoFunds
		case errors.As(err, &refused) && refused.status/100 == 4:
			code = noticeMoveRefused
		default:
			slog.Warn("dashboard: opening move failed", "method", r.Method, "path", r.URL.Path, "err", err)
			code = noticeMoveUnconfirmed
		}
	}
	http.Redirect(w, r, link(subaccountHref(id), "notice", code), http.StatusSeeOther)
}

// parse reads the form: the sub-account to create and the opening amount in cents (0 for none). The problem is what to
// tell the customer, "" when the form is good. A limit left empty is 0, so accounts-api's default applies.
func (p newSubaccountPage) parse() (in newSubaccount, opening int64, problem string) {
	if n := utf8.RuneCountInString(p.Name); n < 1 || n > maxSubaccountName || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		return in, 0, badSubaccountName
	}
	in.Name = p.Name
	for _, f := range []struct {
		text string
		into *int64
		bad  string
	}{{p.Amount, &opening, badAmount}, {p.PerTxn, &in.PerTxnMinor, badLimit}, {p.Daily, &in.DailyMinor, badLimit}} {
		if f.text == "" {
			continue
		}
		cents, ok := parseCents(f.text)
		if !ok {
			return in, 0, f.bad
		}
		*f.into = cents
	}
	return in, opening, ""
}

// newSubaccountReply shows the form again, on a page of its own, with the error and what was typed.
func (s *server) newSubaccountReply(w http.ResponseWriter, r *http.Request, bearer string, p newSubaccountPage) {
	render(w, r, appShell("New sub-account", subaccountsPath, s.pageName(r, bearer), newSubaccountBody(p)))
}
