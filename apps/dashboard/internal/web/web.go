// Package web serves the dashboard's pages: sign up and log in, the account (with Add funds and the account mode), its
// sub-accounts (with Move money), its holds and postings, its API clients, and the operator's ops view (ops.go). The pages are a thin client of accounts-api over REST and keep no state: the
// session is the API's JWT in an HTTP-only cookie, and every poll asks the API again. Add funds asks bank-sim for a
// simulated inbound transfer; the balance moves only when bank-sim's webhook reaches accounts-api.
//
// shortcut: v0 has no Kafka consumer or payment timeline. They need data accounts-api does not expose; add them with the
// live dashboard.
package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
)

const (
	cookieName       = "drizzle_session"
	loginPath        = "/login"
	accountPath      = "/account"
	subaccountsPath  = "/sub-accounts"
	transactionsPath = "/transactions"
	apiClientsPath   = "/api-clients"
	// callBudget bounds one page's calls to accounts-api; a poll that outlives the next poll is of no use.
	callBudget    = 5 * time.Second
	serverTrouble = "Something went wrong on our side. Try again in a moment."
	// tooManyAttempts answers accounts-api's 429 on sign-up and log-in.
	tooManyAttempts = "Too many attempts. Wait a minute and try again."
)

//go:embed static
var static embed.FS

// Deps are what the pages need. HTTP defaults to a client with a timeout and Now to the wall clock.
type Deps struct {
	AccountsURL string
	// BankSimURL is where Add funds sends its simulated bank transfer.
	BankSimURL string
	HTTP       *http.Client
	Now        func() time.Time
	// Ops are the ops view's service clients; nil leaves the /ops pages out.
	Ops *ops.Clients
	// OpsAuth is "user:password" for basic auth on every /ops route; empty leaves the ops pages open (local only).
	OpsAuth string
	// ExplorerURL is the block explorer a settlement's transaction hash links to, as <ExplorerURL>/tx/<hash>; empty
	// shows the hash as text.
	ExplorerURL string
}

type server struct {
	api  *client
	bank *client
	now  func() time.Time
}

// New returns the dashboard's routes. It fails when AccountsURL or BankSimURL is not an http or https URL.
func New(d Deps) (http.Handler, error) {
	for name, raw := range map[string]string{"accounts-api": d.AccountsURL, "bank-sim": d.BankSimURL} {
		if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("web: the %s URL %q is not an http(s) URL", name, raw)
		}
	}
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: callBudget}
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	s := &server{
		api:  &client{name: "accounts-api", base: strings.TrimRight(d.AccountsURL, "/"), http: hc},
		bank: &client{name: "bank-sim", base: strings.TrimRight(d.BankSimURL, "/"), http: hc},
		now:  now,
	}

	mux := http.NewServeMux()
	// Every page route goes through the browser cross-origin check; it exempts GET and answers 403 to a POST from
	// another site.
	guard := http.NewCrossOriginProtection()
	page := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, guard.Handler(secure(h))) }
	page("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, accountPath, http.StatusSeeOther) })
	page("/", s.notFound)
	page("GET /signup", s.signupForm)
	page("POST /signup", s.signup)
	page("GET "+loginPath, s.loginForm)
	page("POST "+loginPath, s.login)
	page("POST /logout", s.logout)
	// A poll of the account page swaps the shelf's cards into the same #shelf element, so its sideways scroll survives.
	page("GET "+accountPath, s.live("Account", accountPath, "#hero,#activity,#shelf:innerHTML",
		func(q url.Values) string { return parseAccountState(q).url() }, s.accountView))
	page("POST "+addFundsPath, s.addFunds)
	page("GET "+addFundsPath+"/{id}", s.fundsStatus)
	page("POST "+modePath, s.setMode)
	page("GET "+subaccountsPath, s.live("Sub-accounts", subaccountsPath, "",
		func(q url.Values) string { return parseSubaccountsState(q).url() }, s.subaccountsView))
	page("GET "+subaccountsPath+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		s.live("Sub-account", subaccountsPath, "", func(q url.Values) string { return subaccountState(id, q).url() }, s.subaccountView(id))(w, r)
	})
	page("POST "+movePath, s.moveMoney)
	page("GET "+newSubaccountPath, s.newSubaccountForm)
	page("POST "+newSubaccountPath, s.createSubaccount)
	page("GET "+transactionsPath, s.live("Transactions", transactionsPath, "",
		func(q url.Values) string { return parseTransactionsState(q).url() }, s.transactionsView))
	page("GET "+apiClientsPath, s.listClients)
	page("POST "+apiClientsPath, s.createClient)
	page("POST "+apiClientsPath+"/{id}/revoke", s.revokeClient)
	if d.Ops != nil {
		if err := addOps(mux, page, *d.Ops, d.OpsAuth, d.ExplorerURL, now); err != nil {
			return nil, err
		}
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	assets, _ := fs.Sub(static, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(assets)))
	return mux, nil
}

// secure sets the headers every page gets. Nothing is cached: a page shows a balance.
func secure(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	}
}

// notFound answers an address no route serves. It asks accounts-api nothing: a session cookie only picks the link.
func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	render(w, r, notFoundPage(err == nil && c.Value != ""))
}

func render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = c.Render(r.Context(), w) // a failed write means the browser left
}

// setSession stores the API's JWT. MaxAge follows the token's own lifetime, so the cookie goes when the token does.
// Lax, not Strict: a link from another site would otherwise arrive without the cookie and look like a lost session. POSTs
// are guarded by the cross-origin check and every GET only reads.
func setSession(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124 wants Secure always, which would keep the cookie off the plain-http local stack
		Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil,
	})
}

// toLogin sends the browser to the log-in page. A poll (htmx) must not follow a 303, because it
// would swap the log-in page into the fragment, so it is told to redirect the whole window instead.
func toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", loginPath)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, loginPath, http.StatusSeeOther)
}

// pageView builds one data page for the signed-in customer from the page's query. now is the clock in the viewer's zone.
type pageView func(ctx context.Context, bearer string, who me, now time.Time, q url.Values) (templ.Component, error)

// live serves one data page. The reply to a poll or a control (htmx) is the fragment alone; a browser navigation, or
// htmx restoring a page from history, gets the whole page. An expired session (accounts-api answers 401) goes to log-in;
// any other failure is a notice inside the fragment, so the polling carries on and the page recovers when the API does.
// selfURL is the page's own URL with the query normalised, which the poll asks for again, worked out before any call so
// a failed call keeps the page's choices. refresh is what a poll replaces (see liveBox).
func (s *server) live(title, path, refresh string, selfURL func(url.Values) string, view pageView) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil || c.Value == "" {
			toLogin(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), callBudget)
		defer cancel()
		var inner templ.Component
		self, parts, status := selfURL(r.URL.Query()), refresh, 0
		who, err := s.api.me(ctx, c.Value)
		if err == nil {
			inner, err = view(ctx, c.Value, who, s.nowFor(r), r.URL.Query())
		}
		switch {
		case isStatus(err, http.StatusUnauthorized):
			setSession(w, r, "", -1)
			toLogin(w, r)
			return
		case errors.Is(err, errNotFound):
			inner, self, parts, status = subaccountNotFound(), "", "", http.StatusNotFound // nothing to poll for
		case err != nil:
			slog.Warn("dashboard: page failed", "method", r.Method, "path", r.URL.Path, "err", err)
			inner = notice(failureNotice(err))
			// The notice replaces the whole box, even when the box polls only parts of itself, and its poll then
			// replaces the whole box again once the API is back.
			parts = ""
			w.Header().Set("HX-Reswap", "outerHTML")
		}
		box := liveBox(self, parts, inner)
		w.Header().Set("Vary", "HX-Request")
		w.Header().Add("Vary", "HX-History-Restore-Request")
		if status != 0 {
			w.WriteHeader(status)
		}
		if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true" {
			render(w, r, box)
			return
		}
		render(w, r, appShell(title, path, who.name(), box))
	}
}

// pageName is the name a whole page that answers a form post shows in the top bar, as the pages that answer a GET do. A
// reply to htmx has no top bar, and a failed read leaves the name out rather than the page.
func (s *server) pageName(r *http.Request, bearer string) string {
	if r.Header.Get("HX-Request") == "true" {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), callBudget)
	defer cancel()
	who, _ := s.api.me(ctx, bearer)
	return who.name()
}

func failureNotice(err error) string {
	var api *apiError
	if errors.As(err, &api) {
		return fmt.Sprintf("accounts-api refused the request (%s). It tries again in 2 seconds.", api.reason)
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "accounts-api is not reachable. It tries again in 2 seconds."
	}
	return "The page could not be loaded. It tries again in 2 seconds."
}

type formPage struct {
	Idem  string
	Email string
	// Name is the sign-up form's optional display name, kept when the form is shown again.
	Name  string
	Error string
}

func (s *server) signupForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, signupPage(formPage{Idem: uuid.NewString()}))
}

func (s *server) loginForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, loginPage(formPage{}))
}

// signup creates the customer under the Idempotency-Key the form carried, so submitting it twice, or from two tabs, makes
// one customer. A form without a key (not from this page) gets a new one.
func (s *server) signup(w http.ResponseWriter, r *http.Request) {
	cr := credentials{Email: strings.TrimSpace(r.PostFormValue("email")), Password: r.PostFormValue("password")}
	name := strings.TrimSpace(r.PostFormValue("display_name")) // empty means none: accounts-api refuses an empty name
	idem := r.PostFormValue("idem")
	if idem == "" {
		idem = uuid.NewString()
	}
	if err := s.api.signUp(r.Context(), ratelimit.ForwardedFor(r), signUpRequest{credentials: cr, DisplayName: name}, idem); err != nil {
		slog.Warn("dashboard: sign-up failed", "method", r.Method, "path", r.URL.Path, "err", err)
		msg := "The account was not created. Use an email address and a password of at least 8 characters."
		switch {
		case isStatus(err, http.StatusConflict) && reasonOf(err) == "email_taken":
			msg = "That email is already registered. Log in instead."
		case isStatus(err, http.StatusUnprocessableEntity) && reasonOf(err) == "invalid_display_name":
			msg = "Use a name of 1 to 100 characters, or leave it empty."
		case isStatus(err, http.StatusTooManyRequests):
			msg = tooManyAttempts
		case !isStatus(err, http.StatusBadRequest):
			msg = serverTrouble
		}
		render(w, r, signupPage(formPage{Idem: uuid.NewString(), Email: cr.Email, Name: name, Error: msg}))
		return
	}
	// The customer exists now, so if the log-in that follows fails the log-in form is the place to retry.
	s.startSession(w, r, cr, func(string) {
		render(w, r, loginPage(formPage{Email: cr.Email, Error: "Your account was created. Log in to continue."}))
	})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	cr := credentials{Email: strings.TrimSpace(r.PostFormValue("email")), Password: r.PostFormValue("password")}
	s.startSession(w, r, cr, func(msg string) { render(w, r, loginPage(formPage{Email: cr.Email, Error: msg})) })
}

// startSession logs in with cr, sets the cookie and goes to the account page; otherwise it calls fail with a message.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, cr credentials, fail func(msg string)) {
	sess, err := s.api.logIn(r.Context(), ratelimit.ForwardedFor(r), cr)
	switch {
	case err == nil && sess.AccessToken != "":
		setSession(w, r, sess.AccessToken, sess.ExpiresIn)
		http.Redirect(w, r, accountPath, http.StatusSeeOther)
	case isStatus(err, http.StatusUnauthorized), isStatus(err, http.StatusBadRequest):
		fail("The email or password is wrong.")
	case isStatus(err, http.StatusTooManyRequests):
		fail(tooManyAttempts)
	default:
		slog.Warn("dashboard: log-in failed", "method", r.Method, "path", r.URL.Path, "err", err)
		fail(serverTrouble)
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	setSession(w, r, "", -1)
	http.Redirect(w, r, loginPath, http.StatusSeeOther)
}

// FormatMoney renders integer minor units in integer arithmetic: "$1,284.50" in USD, "1,284.50 EUR" in any other
// currency, and a negative amount with a true minus sign (U+2212).
// shortcut: assumes two decimal places, which holds for every currency in v1 (USD); read the exponent from the
// account when a currency with another one is added.
func FormatMoney(minor int64, currency string) string {
	sign, u := "", uint64(minor) //nolint:gosec // G115: the sign is handled on the next line
	if minor < 0 {
		sign, u = "−", -u // unsigned negation also covers the smallest int64
	}
	whole := strconv.FormatUint(u/100, 10)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if currency == "USD" {
		return fmt.Sprintf("%s$%s.%02d", sign, whole, u%100)
	}
	return fmt.Sprintf("%s%s.%02d %s", sign, whole, u%100, currency)
}
