package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	defaultClientName = "allowance"
	maxClientName     = 100
	badClientName     = "Use a name of 1 to 100 characters."
)

// apiClientsPage is the API clients page: the create form with the key it was rendered with, what the last create made,
// and the customer's clients. Error belongs to the form and ListError to the list. Created is the reply to a create;
// its Secret is empty when the key had already made the client: accounts-api keeps only a hash of the secret, so the one
// reply that made it is the only one that shows it.
type apiClientsPage struct {
	Idem, Name, Error, ListError string
	Created                      *apiClient
	Clients                      []apiClient
	Now                          time.Time
}

func revokeURL(id string) string { return apiClientsPath + "/" + url.PathEscape(id) + "/revoke" }

// listClients lists the customer's API clients with the create form.
func (s *server) listClients(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, err := s.api.me(ctx, c.Value)
	if err != nil {
		if isStatus(err, http.StatusUnauthorized) {
			setSession(w, r, "", -1)
			toLogin(w, r)
			return
		}
		slog.Warn("dashboard: api clients failed", "method", r.Method, "path", r.URL.Path, "err", err)
		render(w, r, appShell("API clients", apiClientsPath, "", notice(failureNotice(err))))
		return
	}
	p := apiClientsPage{Idem: uuid.NewString(), Name: defaultClientName, Now: s.nowFor(r)}
	if !s.loadClients(ctx, c.Value, &p) {
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	}
	clientsReply(w, r, who.name(), p)
}

// loadClients reads the list into p. A failed read is a notice in p, not a failed page, so a reply that holds a secret
// still shows it. It reports false when the session is gone and there is no secret to show.
func (s *server) loadClients(ctx context.Context, bearer string, p *apiClientsPage) bool {
	var err error
	p.Clients, err = s.api.apiClients(ctx, bearer)
	switch {
	case isStatus(err, http.StatusUnauthorized):
		p.ListError = "Your session ended. Log in again to see the list."
		return p.Created != nil
	case err != nil:
		slog.Warn("dashboard: api clients: list failed", "err", err)
		p.ListError = "The API clients could not be loaded. Reload the page to try again."
	}
	return true
}

// createClient creates a client under the key the form was rendered with (api-client:<idem>), so a double click, a retry
// or two tabs make one client. The reply to the call that made it is the only one with the secret; it is rendered into the
// page and goes nowhere else: no redirect, no cookie, no log line.
func (s *server) createClient(w http.ResponseWriter, r *http.Request) {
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
	name := strings.TrimSpace(r.PostFormValue("name"))
	p := apiClientsPage{Idem: idem, Name: name, Now: s.nowFor(r)}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	var made apiClient
	n := utf8.RuneCountInString(name)
	nameOK := n >= 1 && n <= maxClientName
	if nameOK {
		made, err = s.api.createAPIClient(ctx, c.Value, "api-client:"+idem, name)
	}
	var refused *apiError
	switch {
	case !nameOK:
		p.Error = badClientName
	case err == nil:
		p.Created = &made
		p.Idem, p.Name = uuid.NewString(), defaultClientName
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	case reasonOf(err) == "idempotency_conflict":
		// The key already made a client under another name; a new key lets the next submit be a new client.
		p.Idem = uuid.NewString()
		p.Error = "This form was already sent with another name, so nothing new was created. Check the list below before you create another."
	case errors.As(err, &refused) && refused.status/100 == 4:
		p.Error = "accounts-api refused the new client (" + refused.reason + ")."
	default:
		slog.Warn("dashboard: create api client failed", "method", r.Method, "path", r.URL.Path, "err", err)
		p.Error = "Drizzle did not confirm the new client. Send the same form again: it never creates the same client twice."
	}
	// Its own budget: after a timeout the create's ctx is already spent.
	listCtx, listCancel := context.WithTimeout(r.Context(), callBudget)
	defer listCancel()
	if !s.loadClients(listCtx, c.Value, &p) {
		setSession(w, r, "", -1)
		toLogin(w, r)
		return
	}
	clientsReply(w, r, s.pageName(r, c.Value), p)
}

// revokeClient revokes the client the URL names and returns to the list. accounts-api treats a repeat as a no-op, so a
// double click needs no key.
func (s *server) revokeClient(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		toLogin(w, r)
		return
	}
	id := r.PathValue("id")
	if uuid.Validate(id) != nil {
		http.Error(w, "This is not a client the page lists. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	switch err = s.api.revokeAPIClient(ctx, c.Value, id); {
	case err == nil, isStatus(err, http.StatusNotFound):
		http.Redirect(w, r, apiClientsPath, http.StatusSeeOther)
	case isStatus(err, http.StatusUnauthorized):
		setSession(w, r, "", -1)
		toLogin(w, r)
	default:
		slog.Warn("dashboard: revoke api client failed", "method", r.Method, "path", r.URL.Path, "err", err)
		p := apiClientsPage{Idem: uuid.NewString(), Name: defaultClientName, Now: s.nowFor(r), Error: "Drizzle did not confirm the revoke. Try again."}
		listCtx, listCancel := context.WithTimeout(r.Context(), callBudget)
		defer listCancel()
		s.loadClients(listCtx, c.Value, &p)
		clientsReply(w, r, s.pageName(r, c.Value), p)
	}
}

// clientsReply answers htmx with the page's body alone; a form posted without JavaScript gets the whole page.
func clientsReply(w http.ResponseWriter, r *http.Request, who string, p apiClientsPage) {
	if r.Header.Get("HX-Request") == "true" {
		render(w, r, apiClientsBody(p))
		return
	}
	render(w, r, appShell("API clients", apiClientsPath, who, apiClientsBody(p)))
}
