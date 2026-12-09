package web

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/google/uuid"
)

const (
	addFundsPath = "/account/add-funds"
	modePath     = "/account/mode"
	// maxFormCents caps the amount of one form, an added transfer or a move, at $1,000,000.00.
	maxFormCents = 100_000_000
	badAmount    = "Enter an amount from $0.01 to $1,000,000.00, such as 25 or 25.50."
)

// fundsForm is the Add funds panel: the form with the key it was rendered with, or, once bank-sim has the transfer, the
// pending transfer.
type fundsForm struct {
	Idem, Amount, Error string
	Sent                *sentTransfer
}

type sentTransfer struct {
	ID     string
	Amount int64
}

// addFunds asks bank-sim for a simulated inbound transfer under the key the form was rendered with (addfunds:<idem>),
// so a double click, a retry or two tabs make one transfer. The page never changes the balance: bank-sim's webhook to
// accounts-api does.
func (s *server) addFunds(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	idem := r.PostFormValue("idem")
	if _, err := uuid.Parse(idem); err != nil {
		http.Error(w, "This form has no valid key. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	f := fundsForm{Idem: idem, Amount: strings.TrimSpace(r.PostFormValue("amount"))}
	cents, ok := parseCents(f.Amount)
	if !ok {
		f.Error = badAmount
		fundsReply(w, r, s.pageName(r, c.Value), f)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	var id string
	if err == nil {
		id, err = who.accountID()
	}
	var t bankTransfer
	if err == nil {
		t, err = s.bank.sendBankTransfer(ctx, "addfunds:"+idem, id, cents)
	}
	switch {
	case err == nil:
		f.Sent = &sentTransfer{ID: t.ID, Amount: cents}
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	case isStatus(err, http.StatusConflict):
		// The key already made a transfer of another amount; a new key lets the next submit be a new transfer.
		f.Idem = uuid.NewString()
		f.Error = "This form was already sent with another amount, so nothing new was sent. Check the activity before you add funds again."
	default:
		slog.Warn("dashboard: add funds failed", "method", r.Method, "path", r.URL.Path, "err", err)
		f.Error = "The bank did not confirm the transfer. Send the form again: it never makes the same transfer twice."
	}
	fundsReply(w, r, s.pageName(r, c.Value), f)
}

// maxTransferIDLen is bank-sim's longest transfer ID; a longer one is not looked up.
const maxTransferIDLen = 255

// fundsStatus answers the pending notice's poll with where its transfer stands. It only reads: the notice never sends the
// form again, so a poll can never make a transfer, whatever bank-sim has forgotten. Delivered is Confirmed and failed says
// so; either replaces the notice, which ends its polling. A transfer that is unknown, or funds another account than the
// customer's, replaces the notice with nothing. Bank-sim not answering changes nothing (204), so the notice polls again.
func (s *server) fundsStatus(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, accountPath, http.StatusSeeOther)
		return
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	var account string
	if err == nil {
		account, err = who.accountID()
	}
	var t bankTransfer
	if err == nil && len(id) <= maxTransferIDLen {
		t, err = s.bank.bankTransferByID(ctx, id)
	}
	switch {
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
	case err != nil && !isStatus(err, http.StatusNotFound):
		slog.Warn("dashboard: transfer status failed", "method", r.Method, "path", r.URL.Path, "err", err)
		w.WriteHeader(http.StatusNoContent)
	case err != nil || !strings.EqualFold(t.AccountID, account): // err is a 404 here
		render(w, r, templ.NopComponent)
	case t.Status == "delivered":
		render(w, r, fundsConfirmed(t.ID, t.Amount))
	case t.Status == "failed":
		render(w, r, fundsFailed(t.ID, t.Amount))
	default:
		render(w, r, fundsPending(t.ID, t.Amount))
	}
}

// fundsReply answers htmx with the panel alone; a form posted without JavaScript gets it on a page of its own.
func fundsReply(w http.ResponseWriter, r *http.Request, who string, f fundsForm) {
	if r.Header.Get("HX-Request") == "true" {
		render(w, r, fundsPanel(f))
		return
	}
	render(w, r, appShell("Add funds", accountPath, who, fundsPanel(f)))
}

// setMode sets the account mode the form names: show the deposit address (usdc_visible) or hide it (usd). The form
// sends the mode it wants, never a toggle, so a double click lands on the same mode.
func (s *server) setMode(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	mode, ok := map[string]string{"show": "usdc_visible", "hide": "usd"}[r.PostFormValue("deposit_address")]
	if !ok {
		http.Error(w, "This form is not one the page sends. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	var id string
	if err == nil {
		id, err = who.accountID()
	}
	if err == nil {
		err = s.api.setMode(ctx, c.Value, id, mode)
	}
	switch {
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
	case err != nil:
		slog.Warn("dashboard: set mode failed", "method", r.Method, "path", r.URL.Path, "err", err)
		render(w, r, appShell("Account", accountPath, who.name(), notice(serverTrouble)))
	default:
		http.Redirect(w, r, accountPath, http.StatusSeeOther)
	}
}

// parseCents reads a dollar amount ("25", "25.5", "$25.50") into cents in integer arithmetic. It refuses signs,
// separators, exponents, more than two decimals and anything outside $0.01 to $1,000,000.00.
func parseCents(s string) (int64, bool) {
	whole, frac, dot := strings.Cut(strings.TrimPrefix(strings.TrimSpace(s), "$"), ".")
	if whole == "" || len(whole) > 7 || (dot && (frac == "" || len(frac) > 2)) || !digits(whole) || !digits(frac) {
		return 0, false
	}
	frac += "00"[len(frac):]
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	cents := w*100 + f
	return cents, cents >= 1 && cents <= maxFormCents
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
