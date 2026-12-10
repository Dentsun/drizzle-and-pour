package web_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// cardNumber is the number the fake's creating reply carries, as accounts-api's does; no page may show it.
const cardNumber = "4111111111119999"

const (
	firstSub  = "00000001-0000-4000-8000-0000000000aa"
	createRef = "subacct:" + formIdem
	moveKey   = "subacct-move:" + formIdem
	firstPath = "/sub-accounts/" + firstSub
)

// creation is one sub-account the fake made: the body it was made with and its ID.
type creation struct{ body, id string }

// createRoutes serves the create route the way accounts-api does: keyed on the body's reference, never on an Idempotency-Key
// (a header is ignored); 201 the first time, then 200 with the stored sub-account; 409 idempotency_conflict for the same
// reference with another body. The creating reply holds the card number, a repeat does not.
func (f *fakeAccounts) createRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/accounts/{id}/sub-accounts", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(w, r) {
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var in struct{ Reference string }
		_ = json.Unmarshal(raw, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		made, seen := f.creations[in.Reference]
		switch {
		case f.createDown:
			reply(w, 503, `{"reason":"unavailable","message":"down"}`)
		case f.createRefuse || in.Reference == "":
			reply(w, 400, `{"reason":"invalid_request","message":"refused"}`)
		case seen && made.body != string(raw):
			reply(w, 409, `{"reason":"idempotency_conflict","message":"another sub-account"}`)
		case seen:
			reply(w, 200, fmt.Sprintf(`{"subaccount":{"id":%q,"status":"active"},"card":{"last4":"9999"}}`, made.id))
		default:
			made = creation{body: string(raw), id: fmt.Sprintf("%08d-0000-4000-8000-0000000000aa", len(f.creations)+1)}
			f.creations[in.Reference] = made
			f.subDetail[made.id] = fmt.Sprintf(`{"id":%q,"name":"Groceries","status":"active","balance":{"posted_minor":0,"held_minor":0,"available_minor":0},"card":{"last4":"9999","status":"active"}}`, made.id)
			f.subActivity[made.id] = `{"holds":[],"transactions":[]}`
			reply(w, 201, fmt.Sprintf(`{"subaccount":{"id":%q,"status":"active"},"card":{"number":%q,"last4":"9999"}}`, made.id, cardNumber))
		}
	})
}

func (f *fakeAccounts) creationsMade() map[string]creation {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]creation, len(f.creations))
	for k, v := range f.creations {
		out[k] = v
	}
	return out
}

// createSub posts the New sub-account form the way a browser does: a plain post, no htmx. The amount and limits are empty
// unless the test sets them.
func (g *rig) createSub(idem, name string, fields ...string) *httptest.ResponseRecorder {
	form := url.Values{"name": {name}}
	if idem != "" {
		form.Set("idem", idem)
	}
	for i := 0; i+1 < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	return g.do("POST", "/sub-accounts/new", form, g.fake.bearer)
}

// submitCreate names the outcome of one submit: where the browser is sent.
func (g *rig) submitCreate() (string, error) {
	rec := g.createSub(formIdem, "Groceries", "amount", "25.00")
	if rec.Code != http.StatusSeeOther {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Location"), nil
}

// onlyCreation checks that one sub-account was made, under the form's reference, with this body.
func onlyCreation(t *testing.T, g *rig, wantBody string) {
	t.Helper()
	made := g.fake.creationsMade()
	if c, ok := made[createRef]; len(made) != 1 || !ok || c.body != wantBody {
		t.Fatalf("creations %v, want one under %s with body %s", made, createRef, wantBody)
	}
}

// onlyOpeningMove checks that one movement was made, to the new sub-account, under the form's move key.
func onlyOpeningMove(t *testing.T, g *rig, wantBody string) {
	t.Helper()
	made := g.fake.movementsMade()
	m, ok := made["/v1/sub-accounts/"+firstSub+"/allocations "+moveKey]
	if len(made) != 1 || !ok || m.body != wantBody {
		t.Fatalf("movements %v, want one to the new sub-account under %s with body %s", made, moveKey, wantBody)
	}
}

func noMovement(t *testing.T, g *rig) {
	t.Helper()
	if made := g.fake.movementsMade(); len(made) != 0 {
		t.Fatalf("movements %v, want none", made)
	}
}

// noCardCall checks that nothing was sent to a card route: the create issues the card, and replacing it closes it.
func noCardCall(t *testing.T, g *rig) {
	t.Helper()
	g.fake.mu.Lock()
	defer g.fake.mu.Unlock()
	for _, c := range g.fake.calls {
		if strings.Contains(c, "/card") {
			t.Fatalf("call %s: the create issues the card, and no other call may touch it", c)
		}
	}
}

func TestCreateSubaccount_Duplicate_OneSubaccountOneMove(t *testing.T) {
	g := newRig(t)
	idempotencytest.Duplicate(t, g.submitCreate)
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	onlyOpeningMove(t, g, `{"amount_minor":2500}`)
	noCardCall(t, g)
}

func TestCreateSubaccount_Concurrent_OneSubaccountOneMove(t *testing.T) {
	g := newRig(t)
	idempotencytest.Concurrent(t, 20, g.submitCreate)
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	onlyOpeningMove(t, g, `{"amount_minor":2500}`)
	noCardCall(t, g)
}

func TestCreateSubaccount_HappyPath_GoesToItsPageWithACreatedNotice(t *testing.T) {
	g := newRig(t)
	rec := g.createSub(formIdem, "Groceries", "amount", "25.00")
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != firstPath+"?notice=created" {
		t.Fatalf("got %d to %q, want 303 to the new sub-account's page with notice=created", rec.Code, loc)
	}
	page := g.get(rec.Header().Get("Location")).Body.String()
	mustContain(t, page, `id="subaccount-notice"`, "Created.", "Groceries")
	if strings.Contains(rec.Body.String()+page, cardNumber) {
		t.Error("the card number reached the browser; the dashboard never shows it")
	}
}

func TestCreateSubaccount_NoAmount_MakesNoMove(t *testing.T) {
	g := newRig(t)
	rec := g.createSub(formIdem, "Groceries")
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != firstPath+"?notice=created" {
		t.Fatalf("got %d to %q", rec.Code, loc)
	}
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	noMovement(t, g)
	noCardCall(t, g)
}

func TestCreateSubaccount_Limits_AreSentInCents(t *testing.T) {
	g := newRig(t)
	g.createSub(formIdem, "Groceries", "per_txn_limit", "$500.50", "daily_limit", "2000")
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`","per_txn_limit_minor":50050,"daily_limit_minor":200000}`)
}

func TestCreateSubaccount_InsufficientFunds_KeepsTheSubaccountAndSaysWhy(t *testing.T) {
	g := newRig(t)
	g.fake.refuseMoves = true
	rec := g.createSub(formIdem, "Groceries", "amount", "25.00")
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || loc != firstPath+"?notice=move_no_funds" {
		t.Fatalf("got %d to %q, want 303 to the sub-account's page naming the refused move", rec.Code, loc)
	}
	mustContain(t, g.get(loc).Body.String(), `role="alert"`, "insufficient_funds", "Groceries")
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	noMovement(t, g)

	// A refusal is not stored, so the same form, sent again once there are funds, finishes the move under the same keys.
	g.fake.refuseMoves = false
	if again := g.createSub(formIdem, "Groceries", "amount", "25.00"); again.Header().Get("Location") != firstPath+"?notice=created" {
		t.Fatalf("resubmit went to %q, want the same sub-account", again.Header().Get("Location"))
	}
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	onlyOpeningMove(t, g, `{"amount_minor":2500}`)
}

func TestCreateSubaccount_MoveUnconfirmed_KeepsTheSubaccount(t *testing.T) {
	g := newRig(t)
	g.fake.movesDown = true
	rec := g.createSub(formIdem, "Groceries", "amount", "25.00")
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || loc != firstPath+"?notice=move_unconfirmed" {
		t.Fatalf("got %d to %q", rec.Code, loc)
	}
	mustContain(t, g.get(loc).Body.String(), `role="alert"`, "did not confirm")
	g.fake.movesDown = false
	g.createSub(formIdem, "Groceries", "amount", "25.00")
	onlyCreation(t, g, `{"name":"Groceries","reference":"`+createRef+`"}`)
	onlyOpeningMove(t, g, `{"amount_minor":2500}`)
}

func TestCreateSubaccount_Unconfirmed_KeepsTheKeyAndTheForm(t *testing.T) {
	g := newRig(t)
	g.fake.createDown = true
	body := g.createSub(formIdem, "Groceries", "amount", "25.00", "per_txn_limit", "10").Body.String()
	mustContain(t, body, `role="alert"`, "Send the same form again", `value="`+formIdem+`"`, `value="Groceries"`, `value="25.00"`, `value="10"`)
	noMovement(t, g)
}

func TestCreateSubaccount_Refused_KeepsTheFormAndTheKey(t *testing.T) {
	g := newRig(t)
	g.fake.createRefuse = true
	body := g.createSub(formIdem, "Groceries").Body.String()
	mustContain(t, body, `role="alert"`, "invalid_request", `value="`+formIdem+`"`, `value="Groceries"`)
}

func TestCreateSubaccount_SameFormOtherDetails_SaysSoAndGetsANewKey(t *testing.T) {
	g := newRig(t)
	g.createSub(formIdem, "Groceries")
	body := g.createSub(formIdem, "Fuel").Body.String()
	mustContain(t, body, `role="alert"`, "other details")
	if strings.Contains(body, formIdem) {
		t.Error("after a conflict the form must carry a new key, or every submit conflicts again")
	}
	if made := g.fake.creationsMade(); len(made) != 1 {
		t.Fatalf("%d sub-accounts, want 1", len(made))
	}
}

func TestCreateSubaccount_BadForm_KeepsTheFormAndCallsNothing(t *testing.T) {
	type bad struct {
		name   string
		fields []string
		want   string
	}
	for label, c := range map[string]bad{
		"empty name":      {"  ", nil, "1 to 100 characters"},
		"long name":       {strings.Repeat("x", 101), nil, "1 to 100 characters"},
		"control in name": {"a\x07b", nil, "1 to 100 characters"},
		"fractions":       {"Groceries", []string{"amount", "10.005"}, "Enter an amount"},
		"zero amount":     {"Groceries", []string{"amount", "0"}, "Enter an amount"},
		"too much":        {"Groceries", []string{"amount", "1000000.01"}, "Enter an amount"},
		"negative":        {"Groceries", []string{"amount", "-5"}, "Enter an amount"},
		"bad limit":       {"Groceries", []string{"per_txn_limit", "abc"}, "spending limit"},
		"bad daily":       {"Groceries", []string{"daily_limit", "0"}, "spending limit"},
	} {
		t.Run(label, func(t *testing.T) {
			g := newRig(t)
			rec := g.createSub(formIdem, c.name, c.fields...)
			mustContain(t, rec.Body.String(), `role="alert"`, c.want, `value="`+formIdem+`"`)
			if rec.Code != http.StatusOK || len(g.fake.creationsMade()) != 0 {
				t.Fatalf("got %d and %d creations, want the form again and none", rec.Code, len(g.fake.creationsMade()))
			}
			for _, call := range g.fake.calls {
				if strings.HasPrefix(call, "POST ") {
					t.Fatalf("%s reached accounts-api; a bad form is refused before any call", call)
				}
			}
		})
	}
}

func TestCreateSubaccount_RefusesAFormThePageDidNotSend(t *testing.T) {
	g := newRig(t)
	for name, idem := range map[string]string{"no key": "", "bad key": "x"} {
		if rec := g.createSub(idem, "Groceries"); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	if len(g.fake.creationsMade()) != 0 {
		t.Fatal("a form without a valid key made a sub-account")
	}
}

func TestCreateSubaccount_ExpiredSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	rec := g.createSub(formIdem, "Groceries", "amount", "1")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || len(g.fake.creationsMade()) != 0 {
		t.Fatalf("got %d to %q, want a redirect to log-in and no sub-account", rec.Code, rec.Header().Get("Location"))
	}
}

func TestCreateSubaccount_NoCookie_GoesToLogin(t *testing.T) {
	g := newRig(t)
	for _, method := range []string{"GET", "POST"} {
		var form url.Values
		if method == "POST" {
			form = url.Values{"name": {"x"}, "idem": {formIdem}}
		}
		rec := g.do(method, "/sub-accounts/new", form, "")
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s: got %d to %q, want a redirect to log-in", method, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestCreateSubaccount_FromAnotherSite_IsRefused(t *testing.T) {
	g := newRig(t)
	form := url.Values{"idem": {formIdem}, "name": {"Groceries"}}
	rec := g.do("POST", "/sub-accounts/new", form, g.fake.bearer, "Sec-Fetch-Site", "cross-site")
	if rec.Code != http.StatusForbidden || len(g.fake.creationsMade()) != 0 {
		t.Fatalf("got %d, want 403 and no sub-account", rec.Code)
	}
}

func TestNewSubaccountForm_DrawsAFreshKeyEachTime(t *testing.T) {
	g := newRig(t)
	first, second := g.get("/sub-accounts/new").Body.String(), g.get("/sub-accounts/new").Body.String()
	mustContain(t, first, `<form id="new-subaccount-form"`, `method="post" action="/sub-accounts/new"`, `name="name"`, `name="amount"`,
		`name="per_txn_limit"`, `name="daily_limit"`, "Every sub-account comes with a card")
	for _, body := range []string{first, second} {
		if strings.Contains(body, "hx-post") || strings.Contains(body, "every 2s") {
			t.Errorf("the form must be a plain post on a page that never polls:\n%s", body)
		}
	}
	key := func(body string) string {
		_, after, _ := strings.Cut(body, `name="idem" value="`)
		k, _, _ := strings.Cut(after, `"`)
		return k
	}
	if k1, k2 := key(first), key(second); k1 == "" || k1 == k2 {
		t.Errorf("keys %q and %q, want a fresh one on each draw", k1, k2)
	}
}

func TestNewSubaccountButton_OnTheSubaccountsPageAndTheAccountShelf(t *testing.T) {
	g := newRig(t)
	for _, path := range []string{"/sub-accounts", "/account"} {
		mustContain(t, g.get(path).Body.String(), `id="new-subaccount"`, `href="/sub-accounts/new"`)
	}
}

// The sub-account page polls its own URL every 2 seconds; a notice that is not in that URL would vanish on the first poll.
func TestSubaccountPage_NoticeSurvivesThePoll(t *testing.T) {
	g := newRig(t)
	g.fake.refuseMoves = true
	g.createSub(formIdem, "Groceries", "amount", "25.00")
	page := g.get(firstPath + "?notice=move_no_funds").Body.String()
	mustContain(t, page, `hx-get="`+firstPath+`?notice=move_no_funds"`, "insufficient_funds")
	poll := g.do("GET", firstPath+"?notice=move_no_funds", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	mustContain(t, poll, "insufficient_funds")
}

func TestSubaccountPage_UnknownNotice_IsIgnored(t *testing.T) {
	g := newRig(t)
	g.createSub(formIdem, "Groceries")
	body := g.get(firstPath + "?notice=%3Cscript%3E").Body.String()
	if strings.Contains(body, "subaccount-notice") || strings.Contains(body, "<script>") {
		t.Errorf("a notice code the page does not know must show nothing:\n%s", body)
	}
}
