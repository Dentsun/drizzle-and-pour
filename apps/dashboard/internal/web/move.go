package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

const movePath = "/sub-accounts/move"

// moveRoutes maps the form's direction to accounts-api's route: "to" allocates to the sub-account, "back" returns from it.
var moveRoutes = map[string]string{"to": "allocations", "back": "returns"}

// moveForm is the Move money panel: the form with the key it was rendered with and the sub-accounts it offers, or, once
// accounts-api has made the move, what moved. Pinned is the direction of a move accounts-api did not confirm: the form then
// offers only that direction and sub-account, so a retry under the same key can only replay it.
type moveForm struct {
	Idem, Subaccount, Amount, Error, Currency, Pinned string
	Options                                           []subaccount
	Done                                              *moved
}

type moved struct {
	Amount int64
	Back   bool
}

// movable is the sub-accounts that can take or return money: accounts-api refuses a pending, closing or closed one.
func movable(subs []subaccount) []subaccount {
	var out []subaccount
	for _, a := range subs {
		if a.Status == "active" || a.Status == "frozen" {
			out = append(out, a)
		}
	}
	return out
}

// moveMoney posts an allocation or a return under the key the form was rendered with (move:<idem>), so a double click, a
// retry or two tabs move the money once. The reply never shows a new balance: the page's poll reads it from accounts-api.
func (s *server) moveMoney(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	f := moveForm{Idem: r.PostFormValue("idem"), Subaccount: r.PostFormValue("subaccount"), Amount: strings.TrimSpace(r.PostFormValue("amount")),
		Currency: r.PostFormValue("currency")}
	direction := r.PostFormValue("direction")
	route, known := moveRoutes[direction]
	if uuid.Validate(f.Idem) != nil || uuid.Validate(f.Subaccount) != nil || !known {
		http.Error(w, "This form is not one the page sends. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	cents, ok := parseCents(f.Amount)
	if ok {
		err = s.api.moveMoney(ctx, c.Value, "move:"+f.Idem, f.Subaccount, route, cents)
	}
	var refused *apiError
	switch {
	case !ok:
		f.Error = badAmount
	case err == nil:
		f.Done = &moved{Amount: cents, Back: direction == "back"}
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	case reasonOf(err) == "idempotency_conflict":
		// The key already moved another amount; a new key lets the next submit be a new move.
		f.Idem = uuid.NewString()
		f.Error = "This form was already sent with another amount, so nothing new was moved. Check the balances before you move money again."
	case reasonOf(err) == "insufficient_funds":
		f.Error = "There is not that much available to move. Money on hold cannot move (insufficient_funds)."
	case errors.As(err, &refused) && refused.status/100 == 4:
		// A refusal is not stored, so the same key can carry a corrected form.
		f.Error = "accounts-api refused the move (" + refused.reason + ")."
	default:
		slog.Warn("dashboard: move money failed", "method", r.Method, "path", r.URL.Path, "err", err)
		f.Error = "Drizzle did not confirm the move. Send the same move again: it never moves the same money twice."
		f.Pinned = direction
	}
	if f.Done == nil {
		// Its own budget: after a timeout the move's ctx is already spent.
		listCtx, listCancel := context.WithTimeout(r.Context(), callBudget)
		defer listCancel()
		f.Options, err = s.moveOptions(listCtx, c.Value)
		if isStatus(err, http.StatusUnauthorized) {
			setSession(w, r, "", -1)
			toLogin(w, r)
			return
		}
		if err != nil {
			slog.Warn("dashboard: move money: sub-accounts unavailable", "method", r.Method, "path", r.URL.Path, "err", err)
		}
		switch {
		case f.Pinned != "":
			f.Options = only(f.Options, f.Subaccount)
		case err != nil:
			f.Error += " The sub-accounts could not be loaded, so reload the page to try again."
		}
	}
	moveReply(w, r, f)
}

// only is the one sub-account an unconfirmed move went to. Without the list it still offers that ID, which the form check
// validated and accounts-api checks is the customer's, so the form and its key survive.
func only(subs []subaccount, id string) []subaccount {
	for _, a := range subs {
		if a.ID == id {
			return []subaccount{a}
		}
	}
	return []subaccount{{ID: id, Name: "The chosen sub-account"}}
}

// moveOptions reads the sub-accounts the form offers again, for a reply that shows the form.
func (s *server) moveOptions(ctx context.Context, bearer string) ([]subaccount, error) {
	who, err := s.api.me(ctx, bearer)
	if err != nil {
		return nil, err
	}
	id, err := who.accountID()
	if err != nil {
		return nil, err
	}
	subs, _, err := s.api.subaccounts(ctx, bearer, id)
	return movable(subs), err
}

// moveReply answers htmx with the panel alone; a form posted without JavaScript gets it on a page of its own.
func moveReply(w http.ResponseWriter, r *http.Request, f moveForm) {
	if r.Header.Get("HX-Request") == "true" {
		render(w, r, movePanel(f))
		return
	}
	render(w, r, appShell("Move money", subaccountsPath, "", movePanel(f)))
}
