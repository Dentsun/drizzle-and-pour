package web_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/web"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

const (
	testEmail    = "ada@example.com"
	testPassword = "correct horse battery"
	accountID    = "11111111-1111-1111-1111-111111111111"
	cookieName   = "drizzle_session"
	minus        = "−"
	// badDisplayName is the name the fake accounts-api refuses with 422.
	badDisplayName = "refused name"
)

// testNow is the pages' clock in every test: a Sunday evening, UTC.
var testNow = time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

// fakeAccounts is an accounts-api stand-in. It checks the bearer, counts the customers it creates by Idempotency-Key and
// serves whatever pages the test sets.
type fakeAccounts struct {
	mu           sync.Mutex
	bearer       string // the one token it accepts
	expired      bool   // answers every authenticated call 401
	logInErr     bool   // answers log-in 503
	meDown       bool   // answers GET /v1/me 503
	created      int    // customers created
	keys         map[string]bool
	calls        []string
	account      string              // JSON of GET /v1/accounts/{id}
	summary      string              // JSON of GET /v1/accounts/{id}/balance-summary
	summaryFails int                 // when not 0, the status the balance summary answers instead
	subaccounts  map[string]string   // the account's whole sub-account list under "", as {"subaccounts":[...]}, newest first; see listSubaccounts
	activity     map[string]string   // GET /v1/accounts/{id}/transactions by cursor
	subDetail    map[string]string   // GET /v1/sub-accounts/{id} by id; an id not here is another customer's or unknown, a 404
	subActivity  map[string]string   // GET /v1/sub-accounts/{id}/transactions by id, or id and ":" and the cursor
	subDown      bool                // answers the sub-account routes 503
	subForbidden bool                // answers the sub-account routes 403
	email        string              // the JSON fragment /v1/me adds after account_ids
	address      string              // GET /v1/accounts/{id}/deposit-address; empty answers 404, as accounts-api does in usd
	patches      []string            // bodies of PATCH /v1/accounts/{id}
	movements    map[string]movement // sub-account allocations and returns by path and Idempotency-Key
	refuseMoves  bool                // answers every new movement 422 insufficient_funds
	movesDown    bool                // answers every movement 503, as if the move never got a reply
	creations    map[string]creation // sub-accounts created by reference; see createRoutes
	createDown   bool                // answers every new sub-account 503, as if the create never got a reply
	createRefuse bool                // answers every new sub-account 400 invalid_request
	apiClients   []apiClient         // API clients by creation order; see apiClientRoutes
	clientsDown  bool                // answers every new API client 503, as if the create never got a reply
	listDown     bool                // answers the API-client list 503
	listExpired  bool                // answers the API-client list 401, as if the session ended after a create
	revokeDown   bool                // answers every revoke 503
	revokes      int                 // clients revoked, a repeat not counted
	signUps      []string            // raw bodies of POST /v1/customers
	forwarded    []string            // X-Forwarded-For of each sign-up and log-in
	limited      bool                // answers sign-up and log-in 429 rate_limited

	activityFailFrom string // a from= value the transactions route answers 503 for
}

func newFake() *fakeAccounts {
	return &fakeAccounts{ //nolint:gosec // G101: a made-up token for the fake
		bearer:      "jwt-for-ada",
		keys:        map[string]bool{},
		account:     `{"id":"` + accountID + `","currency":"USD","status":"active","posted_minor":12345,"held_minor":2500,"available_minor":9845}`,
		summary:     `{"currency":"USD","available_minor":9845,"total_minor":12345,"pending_minor":2500,"subaccount_count":0}`,
		subaccounts: map[string]string{"": `{"subaccounts":[]}`},
		activity:    map[string]string{"": `{"holds":[],"transactions":[]}`},
		subDetail:   map[string]string{},
		subActivity: map[string]string{},
		email:       `,"email":"` + testEmail + `"`,
		movements:   map[string]movement{},
		creations:   map[string]creation{},
	}
}

func (f *fakeAccounts) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
}

func (f *fakeAccounts) authed(w http.ResponseWriter, r *http.Request) bool {
	f.record(r)
	f.mu.Lock()
	ok := !f.expired && r.Header.Get("Authorization") == "Bearer "+f.bearer
	f.mu.Unlock()
	if !ok {
		reply(w, 401, `{"reason":"unauthorized","message":"token expired"}`)
	}
	return ok
}

// limit notes the forwarded-for header of a sign-up or log-in and answers 429 when the fake is set to.
func (f *fakeAccounts) limit(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forwarded = append(f.forwarded, r.Header.Get("X-Forwarded-For"))
	if f.limited {
		w.Header().Set("Retry-After", "30")
		reply(w, 429, `{"reason":"rate_limited","message":"too many"}`)
	}
	return f.limited
}

// inBusinessDates keeps the transactions of an activity page whose business_date is within the request's from and to
// (both included), as accounts-api does; a request with neither gets the page as it is.
func inBusinessDates(page string, q url.Values) string {
	from, to := q.Get("from"), q.Get("to")
	if from == "" && to == "" {
		return page
	}
	var p map[string]json.RawMessage
	var txs []map[string]any
	if json.Unmarshal([]byte(page), &p) != nil || json.Unmarshal(p["transactions"], &txs) != nil {
		return page
	}
	kept := []map[string]any{}
	for _, tx := range txs {
		d, _ := tx["business_date"].(string)
		if (from == "" || d >= from) && (to == "" || d <= to) {
			kept = append(kept, tx)
		}
	}
	p["transactions"], _ = json.Marshal(kept)
	out, _ := json.Marshal(p)
	return string(out)
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakeAccounts) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if f.limit(w, r) {
			return
		}
		key := r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		var in struct {
			Email, Password string
			DisplayName     *string `json:"display_name"`
		}
		_ = json.Unmarshal(raw, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.signUps = append(f.signUps, string(raw))
		if in.DisplayName != nil && *in.DisplayName == badDisplayName {
			reply(w, 422, `{"reason":"invalid_display_name","message":"display_name must be 1 to 100 characters"}`)
			return
		}
		if key == "" {
			reply(w, 400, `{"reason":"invalid_request","message":"Idempotency-Key is required"}`)
			return
		}
		if !f.keys[key] {
			if in.Email == "taken@example.com" {
				reply(w, 409, `{"reason":"email_taken","message":"taken"}`)
				return
			}
			f.keys[key] = true
			f.created++
		}
		reply(w, 201, `{"customer_id":"22222222-2222-2222-2222-222222222222","account_id":"`+accountID+`","email":"`+in.Email+`"}`)
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if f.limit(w, r) {
			return
		}
		var in struct{ Email, Password string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if f.logInErr {
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			return
		}
		if in.Password != testPassword {
			reply(w, 401, `{"reason":"invalid_credentials","message":"no"}`)
			return
		}
		reply(w, 200, `{"access_token":"`+f.bearer+`","token_type":"Bearer","expires_in":900}`)
	})
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		if f.meDown {
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			return
		}
		if f.authed(w, r) {
			reply(w, 200, `{"customer_id":"22222222-2222-2222-2222-222222222222","account_ids":["`+accountID+`"]`+f.email+`}`)
		}
	})
	mux.HandleFunc("GET /v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.authed(w, r) {
			reply(w, 200, f.account)
		}
	})
	mux.HandleFunc("GET /v1/accounts/{id}/balance-summary", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		if f.summaryFails != 0 {
			reply(w, f.summaryFails, `{"reason":"unavailable","message":"no summary"}`)
			return
		}
		reply(w, 200, f.summary)
	})
	mux.HandleFunc("PATCH /v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.authed(w, r) {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.patches = append(f.patches, string(body))
			f.mu.Unlock()
			reply(w, 200, f.account)
		}
	})
	mux.HandleFunc("GET /v1/accounts/{id}/deposit-address", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		if f.address == "" {
			reply(w, 404, `{"reason":"not_found","message":"no such account"}`)
			return
		}
		reply(w, 200, `{"address":"`+f.address+`"}`)
	})
	mux.HandleFunc("GET /v1/accounts/{id}/sub-accounts", func(w http.ResponseWriter, r *http.Request) {
		if f.authed(w, r) {
			reply(w, 200, f.listSubaccounts(r.URL.Query()))
		}
	})
	mux.HandleFunc("GET /v1/accounts/{id}/transactions", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		if f.activityFailFrom != "" && r.URL.Query().Get("from") == f.activityFailFrom {
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			return
		}
		reply(w, 200, inBusinessDates(f.activity[r.URL.Query().Get("cursor")], r.URL.Query()))
	})
	mux.HandleFunc("GET /v1/sub-accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.authed(w, r) {
			f.subReply(w, f.subDetail[r.PathValue("id")])
		}
	})
	mux.HandleFunc("GET /v1/sub-accounts/{id}/transactions", func(w http.ResponseWriter, r *http.Request) {
		if f.authed(w, r) {
			key := r.PathValue("id")
			if c := r.URL.Query().Get("cursor"); c != "" {
				key += ":" + c
				if _, ok := f.subActivity[key]; !ok && !f.subDown { // a cursor accounts-api never issued is a 400, as in life
					reply(w, 400, `{"reason":"invalid_request","message":"invalid cursor"}`)
					return
				}
			}
			f.subReply(w, f.subActivity[key])
		}
	})
	f.movementRoutes(mux)
	f.createRoutes(mux)
	f.apiClientRoutes(mux)
	return mux
}

// subReply answers a sub-account route with body, a 503 when the fake is down and a 404 for no body.
func (f *fakeAccounts) subReply(w http.ResponseWriter, body string) {
	switch {
	case f.subDown:
		reply(w, 503, `{"reason":"unavailable","message":"down"}`)
	case f.subForbidden:
		reply(w, 403, `{"reason":"forbidden","message":"not yours"}`)
	case body == "":
		reply(w, 404, `{"reason":"not_found","message":"no such sub-account"}`)
	default:
		reply(w, 200, body)
	}
}

type rig struct {
	t    *testing.T
	fake *fakeAccounts
	bank *fakeBank
	web  http.Handler
}

func newRig(t *testing.T) *rig {
	t.Helper()
	f, b := newFake(), newFakeBank()
	api := httptest.NewServer(f.handler())
	t.Cleanup(api.Close)
	bank := httptest.NewServer(b.handler())
	t.Cleanup(bank.Close)
	h, err := web.New(web.Deps{AccountsURL: api.URL, BankSimURL: bank.URL, HTTP: api.Client(), Now: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, fake: f, bank: b, web: h}
}

func (g *rig) do(method, path string, form url.Values, bearer string, hdr ...string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.AddCookie(sessionFor(bearer))
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	g.web.ServeHTTP(rec, req)
	return rec
}

func (g *rig) get(path string) *httptest.ResponseRecorder {
	return g.do("GET", path, nil, g.fake.bearer)
}

func sessionFor(value string) *http.Cookie {
	return &http.Cookie{Name: cookieName, Value: value} //nolint:gosec // G124: a request cookie, attributes are the server's to set
}

func sessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	return nil
}

func mustContain(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("page does not contain %q:\n%s", w, body)
		}
	}
}

func TestSignup_CreatesTheCustomerLogsInAndGoesToTheAccount(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {"form-1"}}, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" {
		t.Fatalf("got %d to %q, want 303 to /account", rec.Code, rec.Header().Get("Location"))
	}
	c := sessionCookie(rec)
	if c == nil || c.Value != g.fake.bearer || !c.HttpOnly || c.MaxAge != 900 || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie = %+v, want the token, HttpOnly, SameSite=Lax, 900 s", c)
	}
	if g.fake.created != 1 {
		t.Fatalf("created %d customers, want 1", g.fake.created)
	}
}

func TestSignup_EmailTaken_ShowsTheFormAgain(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/signup", url.Values{"email": {"taken@example.com"}, "password": {testPassword}, "idem": {"form-2"}}, "")
	if rec.Code != http.StatusOK || sessionCookie(rec) != nil {
		t.Fatalf("got %d with cookie %v, want the form and no session", rec.Code, sessionCookie(rec))
	}
	mustContain(t, rec.Body.String(), "already registered", `value="taken@example.com"`)
}

func TestSignup_Duplicate(t *testing.T) {
	g := newRig(t)
	idempotencytest.Duplicate(t, func() (string, error) { return g.submitSignup("one-form") })
	if g.fake.created != 1 {
		t.Fatalf("created %d customers for one form submitted twice, want 1", g.fake.created)
	}
}

func TestSignup_Concurrent(t *testing.T) {
	g := newRig(t)
	idempotencytest.Concurrent(t, 8, func() (string, error) { return g.submitSignup("one-form") })
	if g.fake.created != 1 {
		t.Fatalf("created %d customers for one form submitted 8 times at once, want 1", g.fake.created)
	}
}

// submitSignup posts the sign-up form with the hidden key the page carried and names the outcome.
func (g *rig) submitSignup(idem string) (string, error) {
	rec := g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {idem}}, "")
	c := sessionCookie(rec)
	if rec.Code != http.StatusSeeOther || c == nil {
		return "", fmt.Errorf("got %d and cookie %v", rec.Code, c)
	}
	return rec.Header().Get("Location") + " " + c.Value, nil
}

func TestSignupForm_CarriesAFreshKeyEachTime(t *testing.T) {
	g := newRig(t)
	key := func() string {
		body := g.do("GET", "/signup", nil, "").Body.String()
		_, rest, ok := strings.Cut(body, `name="idem" value="`)
		if !ok {
			t.Fatalf("no hidden idem field:\n%s", body)
		}
		return rest[:strings.Index(rest, `"`)]
	}
	a, b := key(), key()
	if a == "" || a == b {
		t.Fatalf("keys %q and %q, want two different non-empty keys", a, b)
	}
}

func TestLogin_WrongPassword_ShowsTheFormWithoutASession(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/login", url.Values{"email": {testEmail}, "password": {"wrong"}}, "")
	if rec.Code != http.StatusOK || sessionCookie(rec) != nil {
		t.Fatalf("got %d with cookie %v, want the form and no session", rec.Code, sessionCookie(rec))
	}
	mustContain(t, rec.Body.String(), "email or password is wrong")
	if strings.Contains(rec.Body.String(), `value="wrong"`) {
		t.Error("the form must not echo the password")
	}
}

func TestLogin_SetsTheSessionAndGoesToTheAccount(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/login", url.Values{"email": {testEmail}, "password": {testPassword}}, "")
	c := sessionCookie(rec)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" || c == nil || c.Value != g.fake.bearer {
		t.Fatalf("got %d to %q cookie %v", rec.Code, rec.Header().Get("Location"), c)
	}
}

func TestAccount_RendersTheBalancesItIsGiven(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = `{"subaccounts":[
		{"id":"a1","name":"Shopper","status":"active","balance":{"posted_minor":5000,"held_minor":300,"available_minor":4700}},
		{"id":"a2","name":"Booker","status":"frozen","balance":{"posted_minor":900,"held_minor":701,"available_minor":199}}]}`
	rec := g.get("/account")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
	body := rec.Body.String()
	// Available is the main account's 98.45. Sub-account money is set aside apart from it: 47.00 + 1.99 available.
	mustContain(t, body, `<span class="t-figure-xl">$98<small>.45</small></span>`,
		"$48.99 set aside across 2. Separate from Available above.", `<span class="t-figure-lg">$47.00</span>`, `<span class="t-figure-lg">$1.99</span>`,
		`hx-get="/account?order=newest&amp;range=7d&amp;sort=newest" hx-trigger="every 2s"`)
	if strings.Contains(body, "Held by sub-accounts") || strings.Contains(body, "$10.01") {
		t.Error("sub-account money, holds included, sits in each sub-account's own ledger account and belongs on the Sub-accounts tab")
	}
}

func TestAccount_ShelfShorterThanTheList_SaysTheTotalIsMore(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = manySubaccounts(9)
	// Six cards of 1.00 on the shelf, nine sub-accounts in all.
	mustContain(t, g.get("/account").Body.String(), "$6.00 set aside across the 6 shown; 9 sub-accounts in all.")
}

func TestAccount_NoSubaccounts_ShowsZeroSetAside(t *testing.T) {
	g := newRig(t)
	mustContain(t, g.get("/account").Body.String(), "$0.00 set aside across 0.", "No sub-accounts yet.", "No activity in this range.", "Showing 0 of 0")
}

func TestSubaccounts_RendersEachSubAccount(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = `{"subaccounts":[
		{"id":"a1","name":"Shopper","status":"active","balance":{"posted_minor":5000,"held_minor":300,"available_minor":4700}},
		{"id":"a2","name":"Booker <b>","status":"closing","balance":{"posted_minor":-5,"held_minor":0,"available_minor":-5}}]}`
	body := g.get("/sub-accounts").Body.String()
	mustContain(t, body, "Shopper", "$47.00", "$3.00 on hold", "Booker &lt;b&gt;", `<span class="status">Closing</span>`, minus+"$0.05", "Showing 2 of 2")
	if strings.Contains(body, "<b>") {
		t.Error("a sub-account name must be escaped")
	}
	if rec := g.get("/agents"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /agents = %d, want 404: the old page is gone", rec.Code)
	}
}

func TestTransactions_ListsHoldsAndPostingsNewestFirst(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[
		{"id":"h1","lifecycle_id":"LIFE-OLD","held_minor":450,"expires_at":"2026-12-12T23:59:59Z","created_at":"2026-12-05T10:00:00Z"},
		{"id":"h2","lifecycle_id":"LIFE-NEW","held_minor":777,"expires_at":"2026-12-13T23:59:59Z","created_at":"2026-12-06T10:00:00Z"}],
		"transactions":[
		{"id":"t1","type":"adjustment","business_date":"2026-12-05","amount_minor":10000,"created_at":"2026-12-05T09:00:00Z"},
		{"id":"t2","type":"capture","business_date":"2026-12-06","amount_minor":-450,"created_at":"2026-12-06T09:00:00Z"}]}`
	body := g.get("/transactions").Body.String()
	// Holds are money out, so a hold of 4.50 and a capture of 4.50 both read −$4.50.
	mustContain(t, body, `<span class="ref">LIFE-OLD</span>`, `<span class="ref">LIFE-NEW</span>`, minus+"$7.77", "+$100.00", minus+"$4.50",
		"Today, 10:00 · Expires in 7 days", "Yesterday, 10:00 · Expires in 6 days",
		`<span class="caption">Adjustment</span>`, `<span class="caption">Purchase</span>`, `hx-get="/transactions?filter=all" hx-trigger="every 2s"`)
	before(t, body, "LIFE-NEW", "LIFE-OLD")
	before(t, body, "Purchase", "Adjustment")
}

func before(t *testing.T, body, first, second string) {
	t.Helper()
	if i, j := strings.Index(body, first), strings.Index(body, second); i < 0 || j < 0 || i > j {
		t.Errorf("%q should come before %q (at %d and %d)", first, second, i, j)
	}
}

func TestPage_PollingRequest_GetsTheFragmentOnly(t *testing.T) {
	g := newRig(t)
	full := g.get("/account").Body.String()
	frag := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true")
	if !strings.Contains(full, "<html") || strings.Contains(frag.Body.String(), "<html") {
		t.Fatalf("full page has <html>: %v, fragment has it: %v", strings.Contains(full, "<html"), strings.Contains(frag.Body.String(), "<html"))
	}
	mustContain(t, frag.Body.String(), "$123.45", `hx-trigger="every 2s"`)
	if frag.Header().Get("Vary") != "HX-Request" {
		t.Errorf("Vary = %q, want HX-Request", frag.Header().Get("Vary"))
	}
}

// htmx puts the focus back after a swap only on an element with an id, so every control a swap replaces needs one.
func TestPages_EveryControlHasAUniqueID(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = `{"subaccounts":[{"id":"a1","name":"Shopper","status":"active","balance":{"posted_minor":5000,"held_minor":0,"available_minor":5000}}]}`
	anchor := regexp.MustCompile(`<a [^>]*>`)
	id := regexp.MustCompile(` id="([^"]+)"`)
	for _, p := range []string{"/account", "/sub-accounts", "/transactions"} {
		body := g.do("GET", p, nil, g.fake.bearer, "HX-Request", "true").Body.String()
		seen := map[string]bool{}
		controls := 0
		for _, a := range anchor.FindAllString(body, -1) {
			m := id.FindStringSubmatch(a)
			if m == nil {
				if strings.Contains(a, "hx-get") || !strings.Contains(a, "shelf-card") {
					t.Errorf("%s: control without an id: %s", p, a)
				}
				continue
			}
			if seen[m[1]] {
				t.Errorf("%s: id %q is used twice", p, m[1])
			}
			seen[m[1]] = true
			controls++
		}
		if controls == 0 {
			t.Errorf("%s: no controls found", p)
		}
	}
}

func TestAccount_PollRefreshesTheBalanceAndActivityButNotTheShelf(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = `{"subaccounts":[{"id":"a1","name":"Shopper","status":"active","balance":{"posted_minor":5000,"held_minor":0,"available_minor":5000}}]}`
	body := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	mustContain(t, body, `hx-trigger="every 2s" hx-swap="none" hx-select-oob="#hero,#activity,#shelf:innerHTML" hx-disinherit="*"`,
		`<section id="hero"`, `<section id="activity"`)
	before(t, body, `<section id="hero"`, `class="shelf`)
	before(t, body, `class="shelf`, `<section id="activity"`)
}

func TestPages_FailedCall_ReplacesTheWholeBoxAndKeepsTheQuery(t *testing.T) {
	g := newRig(t)
	g.fake.meDown = true
	for p, poll := range map[string]string{
		"/account?range=30d&order=oldest&sort=recent": "/account?order=oldest&amp;range=30d&amp;sort=recent",
		"/sub-accounts?filter=frozen&q=ads":           "/sub-accounts?filter=frozen&amp;q=ads&amp;sort=newest",
		"/transactions?filter=refunds":                "/transactions?filter=refunds",
	} {
		rec := g.do("GET", p, nil, g.fake.bearer, "HX-Request", "true")
		body := rec.Body.String()
		mustContain(t, body, "accounts-api refused the request", `<div id="live" hx-get="`+poll+`" hx-trigger="every 2s" hx-swap="outerHTML">`)
		if strings.Contains(body, "hx-select-oob") || rec.Header().Get("HX-Reswap") != "outerHTML" {
			t.Errorf("%s: a notice must replace the whole box; HX-Reswap = %q", p, rec.Header().Get("HX-Reswap"))
		}
	}
}

func TestPages_NoSession_RedirectToLogin(t *testing.T) {
	g := newRig(t)
	for _, p := range []string{"/account", "/sub-accounts", "/transactions"} {
		rec := g.do("GET", p, nil, "")
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("GET %s without a session = %d to %q, want 303 to /login", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	if len(g.fake.calls) != 0 {
		t.Errorf("accounts-api was called without a session: %v", g.fake.calls)
	}
}

func TestPages_NoSession_DoNotTouchTheCookie(t *testing.T) {
	g := newRig(t)
	if c := sessionCookie(g.do("GET", "/account", nil, "")); c != nil {
		t.Fatalf("got a Set-Cookie %+v for a request that carried no cookie, want none", c)
	}
}

func TestPages_ExpiredSession_RedirectToLoginAndClearTheCookie(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	for _, p := range []string{"/account", "/sub-accounts", "/transactions"} {
		rec := g.get(p)
		c := sessionCookie(rec)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || c == nil || c.MaxAge >= 0 {
			t.Errorf("GET %s with an expired session = %d to %q, cookie %v; want 303 to /login and a cleared cookie", p, rec.Code, rec.Header().Get("Location"), c)
		}
	}
}

func TestPages_ExpiredSession_PollingRequestIsToldToRedirect(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	rec := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true")
	c := sessionCookie(rec)
	if rec.Header().Get("HX-Redirect") != "/login" || rec.Code == http.StatusSeeOther || c == nil || c.MaxAge >= 0 {
		t.Fatalf("got %d, HX-Redirect %q, cookie %v; want HX-Redirect /login, no 303 and a cleared cookie", rec.Code, rec.Header().Get("HX-Redirect"), c)
	}
}

func TestPages_AccountsAPIDown_ShowsANoticeAndKeepsPolling(t *testing.T) {
	f := newFake()
	api := httptest.NewServer(f.handler())
	h, err := web.New(web.Deps{AccountsURL: api.URL, BankSimURL: "http://127.0.0.1:9161", HTTP: api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	api.Close()
	req := httptest.NewRequest("GET", "/account", nil)
	req.AddCookie(sessionFor(f.bearer))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want the page with a notice", rec.Code)
	}
	mustContain(t, rec.Body.String(), "accounts-api is not reachable", `hx-trigger="every 2s"`)
}

func TestPages_UnexpectedReply_ShowsAGenericNotice(t *testing.T) {
	g := newRig(t)
	g.fake.account = `not json`
	body := g.get("/account").Body.String()
	mustContain(t, body, "could not be loaded", `hx-trigger="every 2s"`)
	if strings.Contains(body, "not reachable") {
		t.Error("a bad reply must not be reported as an unreachable accounts-api")
	}
}

func TestSignup_LogInFails_ShowsTheLogInFormWithANote(t *testing.T) {
	g := newRig(t)
	g.fake.logInErr = true
	rec := g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {"form-3"}}, "")
	if rec.Code != http.StatusOK || sessionCookie(rec) != nil {
		t.Fatalf("got %d with cookie %v, want the log-in form and no session", rec.Code, sessionCookie(rec))
	}
	mustContain(t, rec.Body.String(), "account was created", `value="`+testEmail+`"`)
	if g.fake.created != 1 {
		t.Fatalf("created %d customers, want 1", g.fake.created)
	}
}

func TestPages_NeverShowTheToken(t *testing.T) {
	g := newRig(t)
	for _, p := range []string{"/account", "/sub-accounts", "/transactions"} {
		if strings.Contains(g.get(p).Body.String(), g.fake.bearer) {
			t.Errorf("%s shows the session token", p)
		}
	}
}

func TestPages_SendSecurityHeaders(t *testing.T) {
	g := newRig(t)
	h := g.get("/account").Header()
	if h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || !strings.Contains(h.Get("Content-Security-Policy"), "font-src 'self'") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", h)
	}
}

func TestPost_FromAnotherSite_IsRefused(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/login", url.Values{"email": {testEmail}, "password": {testPassword}}, "", "Sec-Fetch-Site", "cross-site")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}
}

func TestLogout_ClearsTheSession(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/logout", url.Values{}, g.fake.bearer)
	c := sessionCookie(rec)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || c == nil || c.MaxAge >= 0 {
		t.Fatalf("got %d to %q cookie %v", rec.Code, rec.Header().Get("Location"), c)
	}
}

func TestStatic_ServesHTMXFromTheBinary(t *testing.T) {
	g := newRig(t)
	rec := g.do("GET", "/static/htmx.min.js", nil, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "htmx") {
		t.Fatalf("got %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

func TestHealthz_NeedsNoSession(t *testing.T) {
	g := newRig(t)
	if rec := g.do("GET", "/healthz", nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestFormatMoney(t *testing.T) {
	for _, c := range []struct {
		minor int64
		cur   string
		want  string
	}{
		{0, "USD", "$0.00"}, {5, "USD", "$0.05"}, {-5, "USD", "−$0.05"}, {100, "USD", "$1.00"}, {-12345, "USD", "−$123.45"},
		{100000, "USD", "$1,000.00"}, {12345678, "USD", "$123,456.78"}, {-99999999, "EUR", "−999,999.99 EUR"},
		{9223372036854775807, "USD", "$92,233,720,368,547,758.07"}, {-9223372036854775808, "USD", "−$92,233,720,368,547,758.08"},
	} {
		if got := web.FormatMoney(c.minor, c.cur); got != c.want {
			t.Errorf("FormatMoney(%d, %s) = %q, want %q", c.minor, c.cur, got, c.want)
		}
	}
}

func TestNew_RejectsABadAccountsURL(t *testing.T) {
	for _, u := range []string{"", "localhost:8090", "ftp://x"} {
		if _, err := web.New(web.Deps{AccountsURL: u}); err == nil {
			t.Errorf("New accepted %q", u)
		}
	}
}

func TestPages_UseTheDrizzleThemeTokensAndFonts(t *testing.T) {
	g := newRig(t)
	for _, p := range []string{"/login", "/signup", "/account", "/sub-accounts", "/transactions"} {
		body := g.get(p).Body.String()
		mustContain(t, body, `<html lang="en" data-theme="drizzle">`, `href="/static/tokens.css"`, `href="/static/style.css"`,
			`href="/static/fonts/InterVariable.woff2" as="font" type="font/woff2"`)
		before(t, body, "/static/tokens.css", "/static/style.css")
		// The CSP allows no inline style, so a style attribute would be dropped by the browser.
		if strings.Contains(body, "style=") {
			t.Errorf("%s has an inline style, which the CSP blocks", p)
		}
	}
}

func TestStatic_ServesTokensFontsAndTheirLicences(t *testing.T) {
	g := newRig(t)
	for path, want := range map[string]string{ //nolint:gosec // G101: file paths and their contents, no credential
		"/static/tokens.css":                        `url("fonts/InterVariable.woff2")`,
		"/static/style.css":                         "var(--",
		"/static/fonts/InterVariable.woff2":         "wOF2",
		"/static/fonts/JetBrainsMonoVariable.woff2": "wOF2",
		"/static/fonts/Inter-OFL.txt":               "SIL Open Font License, Version 1.1",
		"/static/fonts/JetBrainsMono-OFL.txt":       "SIL Open Font License, Version 1.1",
	} {
		rec := g.do("GET", path, nil, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s = %d, want 200 with %q", path, rec.Code, want)
		}
	}
}

func TestTopBar_NamesTheCustomerAndMarksTheCurrentTab(t *testing.T) {
	g := newRig(t)
	body := g.get("/transactions").Body.String()
	mustContain(t, body, `<span class="who-name">`+testEmail+`</span>`, `<a href="/transactions" aria-current="page">Transactions</a>`,
		`<a href="/account">Account</a>`, `<form method="post" action="/logout">`)
	g.fake.email = ""
	if body := g.get("/account").Body.String(); strings.Contains(body, "who-name") {
		t.Error("with no email from accounts-api the top bar must leave the name out, not invent one")
	}
}

func TestPage_HistoryRestore_GetsTheWholePage(t *testing.T) {
	g := newRig(t)
	rec := g.do("GET", "/account", nil, g.fake.bearer, "HX-Request", "true", "HX-History-Restore-Request", "true")
	mustContain(t, rec.Body.String(), "<html", `id="live"`)
}

func TestLogin_PageMatchesTheScreen(t *testing.T) {
	g := newRig(t)
	body := g.do("GET", "/login", nil, "").Body.String()
	mustContain(t, body, `<a class="wordmark" href="/login">Drizzle</a>`, `<h1 class="t-title">Log in</h1>`, `name="email"`, `name="password"`,
		`<button class="btn btn-accent" type="submit">Log in</button>`, `<a href="/signup">Create an account</a>`, "Testnet only. No real cards or money.")
	if strings.Contains(body, "topbar") {
		t.Error("the log-in page has no top bar")
	}
}

// accounts-api limits sign-up and log-in per client address; the dashboard calls it for every browser, so it passes the
// browser's address on, after whatever forwarded-for it was given (accounts-api reads the header only from trusted peers).
func TestSignup_ForwardsTheClientAddress(t *testing.T) {
	g := newRig(t)
	g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {"form-1"}}, "", "X-Forwarded-For", "198.51.100.7")
	want := "198.51.100.7, 192.0.2.1" // httptest's peer address
	if len(g.fake.forwarded) != 2 || g.fake.forwarded[0] != want || g.fake.forwarded[1] != want {
		t.Fatalf("X-Forwarded-For of the sign-up and the log-in: %q, want %q on both", g.fake.forwarded, want)
	}
}

func TestLogin_RateLimited_AsksToWait(t *testing.T) {
	g := newRig(t)
	g.fake.limited = true
	for _, path := range []string{"/login", "/signup"} {
		rec := g.do("POST", path, url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {"form-1"}}, "")
		if rec.Code != http.StatusOK || sessionCookie(rec) != nil {
			t.Fatalf("%s: got %d with cookie %v, want the form and no session", path, rec.Code, sessionCookie(rec))
		}
		mustContain(t, rec.Body.String(), "Too many attempts")
	}
}
