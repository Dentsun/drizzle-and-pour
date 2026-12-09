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
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// movement is one allocation or return the fake made: the request body it was made with and its stored reply.
type movement struct{ body, reply string }

// movementRoutes serves allocations and returns the way accounts-api does: one movement per path and Idempotency-Key, the
// stored reply for a repeat, 409 idempotency_conflict for the same key with another body, and a refusal that is not stored.
func (f *fakeAccounts) movementRoutes(mux *http.ServeMux) {
	for _, kind := range []string{"allocation", "return"} {
		mux.HandleFunc("POST /v1/sub-accounts/{id}/"+kind+"s", func(w http.ResponseWriter, r *http.Request) {
			if !f.authed(w, r) {
				return
			}
			body, _ := io.ReadAll(r.Body)
			key := r.Header.Get("Idempotency-Key")
			scope := r.URL.Path + " " + key
			f.mu.Lock()
			defer f.mu.Unlock()
			switch m, seen := f.movements[scope]; {
			case f.movesDown:
				reply(w, 503, `{"reason":"unavailable","message":"down"}`)
			case key == "":
				reply(w, 400, `{"reason":"invalid_request","message":"Idempotency-Key is required"}`)
			case seen && m.body != string(body):
				reply(w, 409, `{"reason":"idempotency_conflict","message":"another request"}`)
			case seen:
				reply(w, 201, m.reply)
			case f.refuseMoves:
				reply(w, 422, `{"reason":"insufficient_funds","message":"not enough available"}`)
			default:
				var in struct {
					Amount int64 `json:"amount_minor"`
				}
				_ = json.Unmarshal(body, &in)
				m = movement{body: string(body), reply: fmt.Sprintf(`{"transaction_id":"%08d-0000-4000-8000-000000000000","subaccount_id":%q,"kind":%q,"amount_minor":%d}`,
					len(f.movements)+1, r.PathValue("id"), kind, in.Amount)}
				f.movements[scope] = m
				reply(w, 201, m.reply)
			}
		})
	}
}

func (f *fakeAccounts) movementsMade() map[string]movement {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]movement, len(f.movements))
	for k, v := range f.movements {
		out[k] = v
	}
	return out
}

const subID = "33333333-3333-4333-8333-333333333333"

// withSubaccounts gives the account an active sub-account, a frozen one and a closed one.
func withSubaccounts(g *rig) {
	g.fake.subaccounts[""] = `{"subaccounts":[
		{"id":"` + subID + `","name":"Shopper","status":"active","balance":{"posted_minor":5000,"held_minor":0,"available_minor":5000}},
		{"id":"44444444-4444-4444-8444-444444444444","name":"Booker","status":"frozen","balance":{"posted_minor":0,"held_minor":0,"available_minor":0}},
		{"id":"55555555-5555-4555-8555-555555555555","name":"Gone","status":"closed","balance":{"posted_minor":0,"held_minor":0,"available_minor":0}}]}`
}

// moveMoney posts the Move money form the way htmx does.
func (g *rig) moveMoney(idem, direction, amount string) *httptest.ResponseRecorder {
	form := url.Values{"subaccount": {subID}, "direction": {direction}, "amount": {amount}, "currency": {"USD"}}
	if idem != "" {
		form.Set("idem", idem)
	}
	return g.do("POST", "/sub-accounts/move", form, g.fake.bearer, "HX-Request", "true")
}

// submitMove names the outcome of one submit: the panel the reply shows once the move is made.
func (g *rig) submitMove() (string, error) {
	rec := g.moveMoney(formIdem, "to", "10.50")
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `id="move-done"`) {
		return "", fmt.Errorf("got %d: %s", rec.Code, body)
	}
	return rec.Body.String(), nil
}

func onlyMovement(t *testing.T, g *rig, wantPath, wantBody string) {
	t.Helper()
	made := g.fake.movementsMade()
	m, ok := made[wantPath+" move:"+formIdem]
	if len(made) != 1 || !ok || m.body != wantBody {
		t.Fatalf("movements %v, want one at %s under move:%s with body %s", made, wantPath, formIdem, wantBody)
	}
}

func TestMoveMoney_Duplicate_OneAllocation(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	idempotencytest.Duplicate(t, g.submitMove)
	onlyMovement(t, g, "/v1/sub-accounts/"+subID+"/allocations", `{"amount_minor":1050}`)
}

func TestMoveMoney_Concurrent_OneAllocation(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	idempotencytest.Concurrent(t, 8, g.submitMove)
	onlyMovement(t, g, "/v1/sub-accounts/"+subID+"/allocations", `{"amount_minor":1050}`)
}

func TestMoveMoney_BackDirection_PostsReturn(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	body := g.moveMoney(formIdem, "back", "10.50").Body.String()
	mustContain(t, body, `id="move-done"`, "$10.50", "back to your main balance")
	onlyMovement(t, g, "/v1/sub-accounts/"+subID+"/returns", `{"amount_minor":1050}`)
}

func TestMoveMoney_InsufficientFunds_ShowsReason(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	g.fake.refuseMoves = true
	body := g.moveMoney(formIdem, "to", "10.50").Body.String()
	// A refusal is not stored, so the form keeps its key for a corrected amount.
	mustContain(t, body, `role="alert"`, "insufficient_funds", `value="`+formIdem+`"`, `value="10.50"`, `<option value="`+subID+`" selected>`)
	if made := g.fake.movementsMade(); len(made) != 0 {
		t.Fatalf("movements %v, want none", made)
	}
}

// A move with no reply may have landed, so the form must come back with its key and pinned to the same move, even when the
// sub-account list cannot be read either: a reload would mint a new key and could move the money twice.
func TestMoveMoney_Unconfirmed_KeepsTheKey(t *testing.T) {
	for name, listDown := range map[string]bool{"list read": false, "list down": true} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t)
			withSubaccounts(g)
			g.fake.movesDown = true
			g.fake.meDown = listDown
			body := g.moveMoney(formIdem, "back", "10.50").Body.String()
			mustContain(t, body, `role="alert"`, "Send the same move again", `value="`+formIdem+`"`, `value="10.50"`,
				`<option value="`+subID+`"`, `id="move-back"`)
			for _, other := range []string{`id="move-to"`, "Booker", "could not be loaded"} {
				if strings.Contains(body, other) {
					t.Errorf("an unconfirmed move's form must offer only the same move; it shows %s:\n%s", other, body)
				}
			}
			if listDown {
				mustContain(t, body, "The chosen sub-account")
			} else {
				mustContain(t, body, ">Shopper</option>")
			}
		})
	}
}

func TestMoveMoney_AmountParsedToCents_NoFloat(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	body := g.moveMoney(formIdem, "to", "10.005").Body.String()
	mustContain(t, body, `role="alert"`, "Enter an amount", `value="`+formIdem+`"`)
	for _, c := range g.fake.calls {
		if strings.HasPrefix(c, "POST ") {
			t.Fatalf("10.005 reached accounts-api as %s; it must be refused before any movement", c)
		}
	}
	g.moveMoney(formIdem, "to", "10.50")
	onlyMovement(t, g, "/v1/sub-accounts/"+subID+"/allocations", `{"amount_minor":1050}`)
}

func TestMoveMoney_RefusesAFormThePageDidNotSend(t *testing.T) {
	g := newRig(t)
	for name, form := range map[string]url.Values{
		"no key":          {"subaccount": {subID}, "direction": {"to"}, "amount": {"1"}},
		"bad key":         {"idem": {"x"}, "subaccount": {subID}, "direction": {"to"}, "amount": {"1"}},
		"bad direction":   {"idem": {formIdem}, "subaccount": {subID}, "direction": {"sideways"}, "amount": {"1"}},
		"bad sub-account": {"idem": {formIdem}, "subaccount": {"../accounts"}, "direction": {"to"}, "amount": {"1"}},
	} {
		if rec := g.do("POST", "/sub-accounts/move", form, g.fake.bearer); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	if made := g.fake.movementsMade(); len(made) != 0 {
		t.Fatalf("movements %v, want none", made)
	}
}

func TestMoveMoney_SameFormOtherAmount_SaysSoAndGetsANewKey(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	g.moveMoney(formIdem, "to", "10.50")
	body := g.moveMoney(formIdem, "to", "11.00").Body.String()
	mustContain(t, body, `role="alert"`, "another amount")
	if strings.Contains(body, formIdem) {
		t.Error("after a conflict the form must carry a new key, or every submit conflicts again")
	}
	if made := g.fake.movementsMade(); len(made) != 1 {
		t.Fatalf("%d movements, want 1", len(made))
	}
}

func TestMoveMoney_ExpiredSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	rec := g.moveMoney(formIdem, "to", "10.50")
	if rec.Header().Get("HX-Redirect") != "/login" || len(g.fake.movementsMade()) != 0 {
		t.Fatalf("got %d, HX-Redirect %q; want a redirect to log-in and no movement", rec.Code, rec.Header().Get("HX-Redirect"))
	}
}

func TestMoveMoney_FromAnotherSite_IsRefused(t *testing.T) {
	g := newRig(t)
	form := url.Values{"idem": {formIdem}, "subaccount": {subID}, "direction": {"to"}, "amount": {"1"}}
	rec := g.do("POST", "/sub-accounts/move", form, g.fake.bearer, "Sec-Fetch-Site", "cross-site")
	if rec.Code != http.StatusForbidden || len(g.fake.movementsMade()) != 0 {
		t.Fatalf("got %d, want 403 and no movement", rec.Code)
	}
}

// The sub-accounts page polls its whole box every 2 seconds. The form sits in a preserved slot, so the poll never swaps in
// a new key under a typed amount; the form's own reply carries no hx-preserve, or htmx would keep the old panel instead.
func TestSubaccounts_MoveFormKeepsItsKeyAcrossPolls(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	key := regexp.MustCompile(`name="idem" value="([^"]+)"`)
	first := g.get("/sub-accounts").Body.String()
	second := g.do("GET", "/sub-accounts", nil, g.fake.bearer, "HX-Request", "true").Body.String()
	k1, k2 := key.FindStringSubmatch(first), key.FindStringSubmatch(second)
	if k1 == nil || k2 == nil || k1[1] == k2[1] {
		t.Fatalf("keys %v and %v, want a fresh one on each render", k1, k2)
	}
	mustContain(t, second, `<div id="move-slot" hx-preserve="true">`, `hx-target="#move"`, "Move to sub-account", "Move back",
		`<option value="`+subID+`">Shopper</option>`, "Booker")
	if strings.Contains(regexp.MustCompile(`(?s)<select.*?</select>`).FindString(second), "Gone") {
		t.Error("a closed sub-account cannot take or return money, so the form must not offer it")
	}
	for _, reply := range []string{g.moveMoney(formIdem, "to", "abc").Body.String(), g.moveMoney(formIdem, "to", "1").Body.String()} {
		if strings.Contains(reply, "hx-preserve") {
			t.Errorf("the form's reply carries hx-preserve:\n%s", reply)
		}
	}
}

func TestSubaccounts_NoSubaccounts_NoMoveForm(t *testing.T) {
	g := newRig(t)
	if body := g.get("/sub-accounts").Body.String(); strings.Contains(body, `id="move-form"`) {
		t.Error("with no sub-account there is nothing to move money to")
	}
}

// A move posted without JavaScript is answered with a whole page, and its top bar names the customer as the GET pages do.
func TestMoveMoney_FullPageReply_KeepsTheNameInTheTopBar(t *testing.T) {
	g := newRig(t)
	withSubaccounts(g)
	form := url.Values{"idem": {formIdem}, "subaccount": {subID}, "direction": {"to"}, "amount": {"10.50"}, "currency": {"USD"}}
	for name, amount := range map[string]string{"done": "10.50", "refused": "10.005"} {
		form.Set("amount", amount)
		rec := g.do("POST", "/sub-accounts/move", form, g.fake.bearer)
		mustContain(t, rec.Body.String(), "<html", `<span class="who-name">`+testEmail+`</span>`)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}
}
