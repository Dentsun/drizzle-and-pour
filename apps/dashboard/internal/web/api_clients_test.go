package web_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

const (
	clientA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	clientB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// apiClient is one client the fake accounts-api holds.
type apiClient struct {
	ID, Name, Status, Secret, key, body string
	Scopes                              []string
	CreatedAt                           time.Time
}

// json is the client as accounts-api shows it: the secret only when asked, as in the reply that created it.
func (c apiClient) json(withSecret bool) string {
	b, _ := json.Marshal(map[string]any{"id": c.ID, "name": c.Name, "scopes": c.Scopes, "status": c.Status, "created_at": c.CreatedAt})
	if withSecret {
		b = append(b[:len(b)-1], fmt.Sprintf(`,"secret":%q}`, c.Secret)...)
	}
	return string(b)
}

// apiClientRoutes serves the API-client routes the way accounts-api does: one client per Idempotency-Key, the stored client
// without its secret for a repeat, 409 idempotency_conflict for the same key with another body, and a revoke that repeats
// harmlessly.
func (f *fakeAccounts) apiClientRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/api-clients", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		key := r.Header.Get("Idempotency-Key")
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.apiClients {
			if c.key == key && key != "" {
				if c.body != string(body) {
					reply(w, 409, `{"reason":"idempotency_conflict","message":"another request"}`)
					return
				}
				reply(w, 201, c.json(false))
				return
			}
		}
		switch {
		case f.clientsDown:
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
		case key == "":
			reply(w, 400, `{"reason":"invalid_request","message":"Idempotency-Key is required"}`)
		default:
			var in struct {
				Name   string   `json:"name"`
				Scopes []string `json:"scopes"`
			}
			_ = json.Unmarshal(body, &in)
			if strings.IndexFunc(in.Name, unicode.IsControl) >= 0 { // accounts-api refuses a control character in a name
				reply(w, 400, `{"reason":"invalid_request","message":"name must be 1 to 100 characters with no control characters"}`)
				return
			}
			n := len(f.apiClients) + 1
			c := apiClient{ID: fmt.Sprintf("%08d-cccc-4ccc-8ccc-cccccccccccc", n), Name: in.Name, Status: "active", Scopes: in.Scopes,
				Secret: fmt.Sprintf("s3cret-%d-value", n), key: key, body: string(body), CreatedAt: testNow}
			f.apiClients = append(f.apiClients, c)
			reply(w, 201, c.json(true))
		}
	})
	mux.HandleFunc("GET /v1/api-clients", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case f.listDown:
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			return
		case f.listExpired:
			reply(w, 401, `{"reason":"unauthorized","message":"token expired"}`)
			return
		}
		rows := make([]string, 0, len(f.apiClients))
		for i := len(f.apiClients) - 1; i >= 0; i-- {
			rows = append(rows, f.apiClients[i].json(false))
		}
		reply(w, 200, `{"clients":[`+strings.Join(rows, ",")+`]}`)
	})
	mux.HandleFunc("DELETE /v1/api-clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.revokeDown {
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			return
		}
		for i, c := range f.apiClients {
			if c.ID == r.PathValue("id") {
				if c.Status != "revoked" {
					f.apiClients[i].Status = "revoked"
					f.revokes++
				}
				reply(w, 200, f.apiClients[i].json(false))
				return
			}
		}
		reply(w, 404, `{"reason":"not_found","message":"no such client"}`)
	})
}

func (f *fakeAccounts) clientsMade() []apiClient {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiClient(nil), f.apiClients...)
}

func (f *fakeAccounts) seedClients() {
	f.apiClients = []apiClient{
		{ID: clientA, Name: "allowance", Status: "active", Scopes: []string{"sub-accounts"}, CreatedAt: testNow.Add(-48 * time.Hour)},
		{ID: clientB, Name: "old-agent", Status: "revoked", Scopes: []string{"sub-accounts"}, CreatedAt: testNow.Add(-72 * time.Hour)},
	}
}

// createClient posts the create form the way htmx does.
func (g *rig) createClient(idem, name string) *httptest.ResponseRecorder {
	form := url.Values{"name": {name}}
	if idem != "" {
		form.Set("idem", idem)
	}
	return g.do("POST", "/api-clients", form, g.fake.bearer, "HX-Request", "true")
}

func TestAPIClients_ListsTheClientsWithRevokeOnActiveOnes(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	rec := g.get("/api-clients")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
	body := rec.Body.String()
	mustContain(t, body, "API clients", "allowance", clientA, "old-agent", clientB, "sub-accounts", "Revoked",
		`action="/api-clients/`+clientA+`/revoke"`, `name="idem"`, `value="allowance"`)
	if strings.Contains(body, `action="/api-clients/`+clientB+`/revoke"`) {
		t.Error("a revoked client has nothing left to revoke")
	}
	if strings.Contains(body, "Paste both into Allowance") {
		t.Error("the secret hint belongs to the reply that created a client")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", rec.Header().Get("Cache-Control"))
	}
}

func TestAPIClients_NoClients_SaysSo(t *testing.T) {
	g := newRig(t)
	mustContain(t, g.get("/api-clients").Body.String(), "No API clients yet.")
}

func TestAPIClients_IsInTheTopNav(t *testing.T) {
	g := newRig(t)
	mustContain(t, g.get("/account").Body.String(), `<a href="/api-clients">API clients</a>`)
	mustContain(t, g.get("/api-clients").Body.String(), `<a href="/api-clients" aria-current="page">API clients</a>`)
}

func TestAPIClients_Create_ShowsTheSecretOnceAndNeverAgain(t *testing.T) {
	g := newRig(t)
	rec := g.createClient(formIdem, "allowance")
	body := rec.Body.String()
	made := g.fake.clientsMade()
	if rec.Code != http.StatusOK || len(made) != 1 {
		t.Fatalf("got %d and %d clients: %s", rec.Code, len(made), body)
	}
	c := made[0]
	mustContain(t, body, c.Secret, c.ID, "Paste both into Allowance's Connections page. The secret is never shown again.")
	if want := `{"name":"allowance","scopes":["sub-accounts"]}`; c.body != want {
		t.Errorf("accounts-api got %s, want %s", c.body, want)
	}
	if c.key != "api-client:"+formIdem {
		t.Errorf("key %q, want api-client:%s", c.key, formIdem)
	}
	if strings.Contains(body, `value="`+formIdem+`"`) {
		t.Error("after a create the form carries a new key, or the next create would repeat this one")
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Location") != "" || len(rec.Result().Cookies()) != 0 {
		t.Errorf("the secret must not reach a header: %v", rec.Header())
	}
	again := g.get("/api-clients").Body.String()
	if strings.Contains(again, c.Secret) || !strings.Contains(again, c.ID) {
		t.Errorf("a reload must list the client without its secret:\n%s", again)
	}
}

func TestAPIClients_CreateWithoutJavaScript_ShowsThePageWithTheSecret(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/api-clients", url.Values{"idem": {formIdem}, "name": {"allowance"}}, g.fake.bearer)
	made := g.fake.clientsMade()
	if len(made) != 1 {
		t.Fatalf("%d clients", len(made))
	}
	mustContain(t, rec.Body.String(), "<html", made[0].Secret)
}

var clientIDOf = regexp.MustCompile(`id="client-created-id"[^>]*>([^<]+)<`)

// created is what the reply to a create form shows: the client's ID, and whether the secret came with it.
func created(g *rig, secrets *atomic.Int32) func() (string, error) {
	return func() (string, error) {
		rec := g.createClient(formIdem, "allowance")
		m := clientIDOf.FindStringSubmatch(rec.Body.String())
		if rec.Code != http.StatusOK || m == nil {
			return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `id="client-secret"`) {
			secrets.Add(1)
		}
		return m[1], nil
	}
}

func onlyClient(t *testing.T, g *rig, secrets *atomic.Int32, calls int) {
	t.Helper()
	if made := g.fake.clientsMade(); len(made) != 1 || made[0].key != "api-client:"+formIdem {
		t.Fatalf("clients %+v, want one under api-client:%s", made, formIdem)
	}
	// Only the reply that created the client has its secret; every repeat says it was already sent.
	if secrets.Load() != 1 {
		t.Fatalf("%d of %d replies showed a secret, want exactly 1", secrets.Load(), calls)
	}
}

func TestAPIClients_Create_Duplicate_OneClient(t *testing.T) {
	g := newRig(t)
	var secrets atomic.Int32
	idempotencytest.Duplicate(t, created(g, &secrets))
	onlyClient(t, g, &secrets, 2)
}

func TestAPIClients_Create_Concurrent_OneClient(t *testing.T) {
	g := newRig(t)
	var secrets atomic.Int32
	idempotencytest.Concurrent(t, 8, created(g, &secrets))
	onlyClient(t, g, &secrets, 8)
}

func TestAPIClients_Create_Repeat_SaysTheSecretIsGone(t *testing.T) {
	g := newRig(t)
	g.createClient(formIdem, "allowance")
	body := g.createClient(formIdem, "allowance").Body.String()
	mustContain(t, body, "already sent", "revoke it and create another")
	if strings.Contains(body, `id="client-secret"`) {
		t.Error("a repeat has no secret to show")
	}
}

func TestAPIClients_Create_SameFormOtherName_SaysSoAndGetsANewKey(t *testing.T) {
	g := newRig(t)
	g.createClient(formIdem, "allowance")
	body := g.createClient(formIdem, "other").Body.String()
	mustContain(t, body, `role="alert"`, "another name")
	if strings.Contains(body, formIdem) {
		t.Error("after a conflict the form must carry a new key, or every submit conflicts again")
	}
	if made := g.fake.clientsMade(); len(made) != 1 {
		t.Fatalf("%d clients, want 1", len(made))
	}
}

func TestAPIClients_Create_BadForms_AreRefusedBeforeAnyCall(t *testing.T) {
	g := newRig(t)
	for name, form := range map[string]url.Values{
		"no key":  {"name": {"allowance"}},
		"bad key": {"idem": {"x"}, "name": {"allowance"}},
	} {
		if rec := g.do("POST", "/api-clients", form, g.fake.bearer); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	for _, n := range []string{"  ", strings.Repeat("x", 101)} {
		body := g.createClient(formIdem, n).Body.String()
		mustContain(t, body, `role="alert"`, "1 to 100 characters", `value="`+formIdem+`"`)
	}
	if made := g.fake.clientsMade(); len(made) != 0 {
		t.Fatalf("clients %+v, want none", made)
	}
}

// A create with no reply may have landed, so the form must come back with its key: a retry then repeats it.
func TestAPIClients_Create_Unconfirmed_KeepsTheKey(t *testing.T) {
	g := newRig(t)
	g.fake.clientsDown = true
	body := g.createClient(formIdem, "allowance").Body.String()
	mustContain(t, body, `role="alert"`, "Send the same form again", `value="`+formIdem+`"`, `value="allowance"`)
}

// The client exists once accounts-api answers, so a failed list read must not hide the only copy of the secret.
func TestAPIClients_Create_ListDown_StillShowsTheSecret(t *testing.T) {
	g := newRig(t)
	g.fake.listDown = true
	body := g.createClient(formIdem, "allowance").Body.String()
	made := g.fake.clientsMade()
	if len(made) != 1 {
		t.Fatalf("%d clients", len(made))
	}
	mustContain(t, body, made[0].Secret, "could not be loaded")
}

func TestAPIClients_ListDown_ShowsANotice(t *testing.T) {
	g := newRig(t)
	g.fake.listDown = true
	rec := g.get("/api-clients")
	mustContain(t, rec.Body.String(), `role="alert"`, "could not be loaded")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
}

func (g *rig) revokeClient(id string) *httptest.ResponseRecorder {
	return g.do("POST", "/api-clients/"+id+"/revoke", url.Values{}, g.fake.bearer)
}

func TestAPIClients_Revoke_CallsDeleteAndReturnsToTheList(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	rec := g.revokeClient(clientA)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/api-clients" {
		t.Fatalf("got %d to %q, want 303 to /api-clients", rec.Code, rec.Header().Get("Location"))
	}
	if g.fake.revokes != 1 || g.fake.clientsMade()[0].Status != "revoked" {
		t.Fatalf("revokes %d, clients %+v", g.fake.revokes, g.fake.clientsMade())
	}
	if !slices.Contains(g.fake.calls, "DELETE /v1/api-clients/"+clientA) {
		t.Errorf("calls %v, want the DELETE", g.fake.calls)
	}
	if strings.Contains(g.get("/api-clients").Body.String(), `action="/api-clients/`+clientA+`/revoke"`) {
		t.Error("the revoked client still offers Revoke")
	}
}

func (g *rig) submitRevoke() (string, error) {
	rec := g.revokeClient(clientA)
	if rec.Code != http.StatusSeeOther {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Location"), nil
}

func TestAPIClients_Revoke_Duplicate_RevokesOnce(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	idempotencytest.Duplicate(t, g.submitRevoke)
	if g.fake.revokes != 1 {
		t.Fatalf("%d revokes, want 1", g.fake.revokes)
	}
}

func TestAPIClients_Revoke_Concurrent_RevokesOnce(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	idempotencytest.Concurrent(t, 8, g.submitRevoke)
	if g.fake.revokes != 1 {
		t.Fatalf("%d revokes, want 1", g.fake.revokes)
	}
}

func TestAPIClients_Revoke_RefusesAnIDThatIsNotAUUID(t *testing.T) {
	g := newRig(t)
	if rec := g.revokeClient("not-an-id"); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rec.Code)
	}
	for _, c := range g.fake.calls {
		if strings.HasPrefix(c, "DELETE ") {
			t.Fatalf("%s reached accounts-api", c)
		}
	}
}

func TestAPIClients_ExpiredSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	get := g.get("/api-clients")
	create := g.createClient(formIdem, "allowance")
	revoke := g.revokeClient(clientA)
	if get.Header().Get("Location") != "/login" || create.Header().Get("HX-Redirect") != "/login" || revoke.Header().Get("Location") != "/login" {
		t.Fatalf("get %q, create %q, revoke %q; want log-in for each", get.Header().Get("Location"), create.Header().Get("HX-Redirect"), revoke.Header().Get("Location"))
	}
	if len(g.fake.clientsMade()) != 0 {
		t.Fatal("a client was made without a session")
	}
}

func TestAPIClients_NoSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	for _, rec := range []*httptest.ResponseRecorder{g.do("GET", "/api-clients", nil, ""), g.do("POST", "/api-clients", url.Values{"idem": {formIdem}, "name": {"a"}}, ""),
		g.do("POST", "/api-clients/"+clientA+"/revoke", url.Values{}, "")} {
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("got %d to %q, want 303 to /login", rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestAPIClients_FromAnotherSite_IsRefused(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	create := g.do("POST", "/api-clients", url.Values{"idem": {formIdem}, "name": {"x"}}, g.fake.bearer, "Sec-Fetch-Site", "cross-site")
	revoke := g.do("POST", "/api-clients/"+clientA+"/revoke", url.Values{}, g.fake.bearer, "Sec-Fetch-Site", "cross-site")
	if create.Code != http.StatusForbidden || revoke.Code != http.StatusForbidden || g.fake.revokes != 0 || len(g.fake.clientsMade()) != 2 {
		t.Fatalf("create %d, revoke %d, revokes %d; want 403, 403 and no change", create.Code, revoke.Code, g.fake.revokes)
	}
}

// htmx settles an element that keeps its id across a swap by copying attributes between the old and the new one, and its
// default list includes style. A style attribute, even an empty one, is blocked by the page's style-src, which logs a
// violation when the create form's reply swaps in, so the page configures htmx not to settle style.
func TestPages_HTMXDoesNotSettleStyleAttributes(t *testing.T) {
	g := newRig(t)
	meta := regexp.MustCompile(`name="htmx-config" content='([^']*)'`).FindStringSubmatch(g.get("/api-clients").Body.String())
	if meta == nil {
		t.Fatal("no htmx-config meta")
	}
	var cfg struct {
		AttributesToSettle []string `json:"attributesToSettle"`
	}
	if err := json.Unmarshal([]byte(meta[1]), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.AttributesToSettle) == 0 || slices.Contains(cfg.AttributesToSettle, "style") {
		t.Fatalf("attributesToSettle = %v, want a list without style", cfg.AttributesToSettle)
	}
}

// A name accounts-api refuses with a 4xx is shown as its refusal, the form keeps its key and name, and nothing is made.
func TestAPIClients_Create_RefusedByAccountsAPI_ShowsTheReasonAndKeepsTheForm(t *testing.T) {
	g := newRig(t)
	rec := g.createClient(formIdem, "bad\x07name")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), `role="alert"`, "accounts-api refused the new client (invalid_request).", `value="`+formIdem+`"`)
	if made := g.fake.clientsMade(); len(made) != 0 {
		t.Fatalf("clients %+v, want none", made)
	}
	if strings.Contains(rec.Body.String(), "Send the same form again") {
		t.Error("a refusal is final: the unconfirmed-create advice does not apply")
	}
}

// The list read that follows a create may find the session over, but the client exists, so its secret still shows.
func TestAPIClients_Create_ListAnswers401_StillShowsTheSecret(t *testing.T) {
	g := newRig(t)
	g.fake.listExpired = true
	rec := g.createClient(formIdem, "allowance")
	made := g.fake.clientsMade()
	if len(made) != 1 || rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "" {
		t.Fatalf("got %d, redirect %q and %d clients, want the page with the secret", rec.Code, rec.Header().Get("HX-Redirect"), len(made))
	}
	mustContain(t, rec.Body.String(), made[0].Secret, "Your session ended. Log in again to see the list.")
}

func TestAPIClients_Revoke_FailsWithAServerError_ShowsAnAlertAndTheList(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	g.fake.revokeDown = true
	rec := g.revokeClient(clientA)
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
		t.Fatalf("got %d to %q, want the page with an alert", rec.Code, rec.Header().Get("Location"))
	}
	mustContain(t, rec.Body.String(), `role="alert"`, "did not confirm the revoke", `action="/api-clients/`+clientA+`/revoke"`)
	if g.fake.revokes != 0 {
		t.Errorf("%d revokes, want none", g.fake.revokes)
	}
}

// A page that answers a form without JavaScript is a whole page, so its top bar names the customer as the GET does.
func TestAPIClients_FullPageReplies_KeepTheNameInTheTopBar(t *testing.T) {
	g := newRig(t)
	g.fake.seedClients()
	create := g.do("POST", "/api-clients", url.Values{"idem": {formIdem}, "name": {"allowance"}}, g.fake.bearer)
	g.fake.revokeDown = true
	revoke := g.revokeClient(clientA)
	for name, rec := range map[string]*httptest.ResponseRecorder{"create": create, "failed revoke": revoke} {
		mustContain(t, rec.Body.String(), `<span class="who-name">`+testEmail+`</span>`)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}
	// htmx replaces the page body only, so it needs no name and asks for none.
	g.forgetCalls()
	g.createClient(formIdem, "another")
	for _, c := range g.fake.calls {
		if strings.HasPrefix(c, "GET /v1/me") {
			t.Errorf("an htmx reply read %s for a top bar it does not render", c)
		}
	}
}
