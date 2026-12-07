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

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/web"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// fakeBank is a bank-sim stand-in for POST /v1/transfers: one transfer per Idempotency-Key, 409 for the same key with
// another body, and every request recorded.
type fakeBank struct {
	mu        sync.Mutex
	down      bool
	transfers map[string]bankTransfer // by Idempotency-Key
}

type bankTransfer struct {
	id   string
	body string
}

func newFakeBank() *fakeBank { return &fakeBank{transfers: map[string]bankTransfer{}} }

func (b *fakeBank) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := r.Header.Get("Idempotency-Key")
		b.mu.Lock()
		defer b.mu.Unlock()
		switch t, seen := b.transfers[key]; {
		case b.down:
			reply(w, 503, `{"error":"bank_unavailable","message":"down"}`)
		case key == "":
			reply(w, 400, `{"error":"invalid_request","message":"Idempotency-Key is required"}`)
		case seen && t.body != string(body):
			reply(w, 409, `{"error":"idempotency_conflict","message":"another body"}`)
		case seen:
			reply(w, 200, `{"id":"`+t.id+`","status":"pending"}`)
		default:
			t = bankTransfer{id: fmt.Sprintf("bt_%d", len(b.transfers)+1), body: string(body)}
			b.transfers[key] = t
			reply(w, 201, `{"id":"`+t.id+`","status":"pending"}`)
		}
	})
	return mux
}

func (b *fakeBank) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.transfers)
}

const formIdem = "5f2b8d1e-3c4a-4e6f-9a7b-1c2d3e4f5a6b"

var transferID = regexp.MustCompile(`bt_[0-9]+`)

// addFunds posts the Add funds form the way htmx does.
func (g *rig) addFunds(idem, amount string) *httptest.ResponseRecorder {
	form := url.Values{"amount": {amount}}
	if idem != "" {
		form.Set("idem", idem)
	}
	return g.do("POST", "/account/add-funds", form, g.fake.bearer, "HX-Request", "true")
}

// submitAddFunds names the outcome of one submit: the bank transfer the reply shows.
func (g *rig) submitAddFunds() (string, error) {
	rec := g.addFunds(formIdem, "25.00")
	id := transferID.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || id == "" {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return id, nil
}

func TestAddFunds_Duplicate_OneBankTransfer(t *testing.T) {
	g := newRig(t)
	idempotencytest.Duplicate(t, g.submitAddFunds)
	if n := g.bank.count(); n != 1 {
		t.Fatalf("%d bank transfers for one form sent twice, want 1", n)
	}
	got, ok := g.bank.transfers["addfunds:"+formIdem]
	if !ok {
		t.Fatalf("transfers %v, want the key addfunds:%s", g.bank.transfers, formIdem)
	}
	var body struct {
		AccountID string `json:"account_id"`
		Amount    int64  `json:"amount_minor"`
	}
	if err := json.Unmarshal([]byte(got.body), &body); err != nil || body.AccountID != accountID || body.Amount != 2500 {
		t.Fatalf("transfer body %s (%v), want the signed-in customer's account and 2500 cents", got.body, err)
	}
}

func TestAddFunds_Concurrent_OneBankTransfer(t *testing.T) {
	g := newRig(t)
	idempotencytest.Concurrent(t, 8, g.submitAddFunds)
	if n := g.bank.count(); n != 1 {
		t.Fatalf("%d bank transfers for one form sent 8 times at once, want 1", n)
	}
}

func TestAddFunds_BalanceUnchangedUntilWebhook(t *testing.T) {
	g := newRig(t)
	before := g.get("/account").Body.String()
	mustContain(t, before, "$98.45")
	rec := g.addFunds(formIdem, "25.00")
	mustContain(t, rec.Body.String(), "Pending", "$25.00", "bt_1")
	g.fake.mu.Lock()
	calls := g.fake.calls
	g.fake.mu.Unlock()
	for _, c := range calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("Add funds called accounts-api with %s; only the bank's webhook may change the balance", c)
		}
	}
	mustContain(t, g.get("/account").Body.String(), "$98.45")

	// The webhook applied: accounts-api now reports the new balance, and the page shows it.
	g.fake.account = `{"id":"` + accountID + `","currency":"USD","mode":"usd","posted_minor":14845,"held_minor":2500,"available_minor":12345}`
	mustContain(t, g.get("/account").Body.String(), "$123.45")
}

func TestAddFunds_SuccessReplacesTheForm(t *testing.T) {
	g := newRig(t)
	body := g.addFunds(formIdem, "25").Body.String()
	if strings.Contains(body, `name="idem"`) || strings.Contains(body, "<form") {
		t.Error("after a transfer is sent the panel has no form, so a late second click sends nothing")
	}
	mustContain(t, body, `id="funds"`, `href="/account"`)
}

func TestAddFunds_RefusesAFormWithoutItsKey(t *testing.T) {
	g := newRig(t)
	for _, idem := range []string{"", "not-a-uuid"} {
		if rec := g.addFunds(idem, "25.00"); rec.Code != http.StatusBadRequest {
			t.Errorf("idem %q: got %d, want 400", idem, rec.Code)
		}
	}
	if n := g.bank.count(); n != 0 {
		t.Fatalf("%d bank transfers, want none", n)
	}
}

func TestAddFunds_BadAmount_ShowsTheFormAgainWithItsKey(t *testing.T) {
	g := newRig(t)
	for _, amount := range []string{"", "abc", "0", "0.00", "-5", "+5", "1.234", "1,000", "1000000.01", "1e3", "12."} {
		rec := g.addFunds(formIdem, amount)
		if rec.Code != http.StatusOK {
			t.Errorf("amount %q: got %d, want the form again", amount, rec.Code)
			continue
		}
		mustContain(t, rec.Body.String(), `role="alert"`, `value="`+formIdem+`"`)
	}
	if n := g.bank.count(); n != 0 {
		t.Fatalf("%d bank transfers for refused amounts, want none", n)
	}
}

func TestAddFunds_SameFormOtherAmount_SaysSoAndSendsNothingNew(t *testing.T) {
	g := newRig(t)
	g.addFunds(formIdem, "25.00")
	body := g.addFunds(formIdem, "30.00").Body.String()
	mustContain(t, body, "another amount")
	if n := g.bank.count(); n != 1 {
		t.Fatalf("%d bank transfers, want 1", n)
	}
}

func TestAddFunds_BankDown_KeepsTheKeyForARetry(t *testing.T) {
	g := newRig(t)
	g.bank.down = true
	rec := g.addFunds(formIdem, "25.00")
	mustContain(t, rec.Body.String(), `role="alert"`, `value="`+formIdem+`"`, `value="25.00"`)
	g.bank.down = false
	if id, err := g.submitAddFunds(); err != nil || id != "bt_1" {
		t.Fatalf("retry: %q %v, want bt_1", id, err)
	}
}

func TestAddFunds_ExpiredSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	rec := g.addFunds(formIdem, "25.00")
	if rec.Header().Get("HX-Redirect") != "/login" || g.bank.count() != 0 {
		t.Fatalf("got %d, HX-Redirect %q, %d transfers; want a redirect to log-in and no transfer", rec.Code, rec.Header().Get("HX-Redirect"), g.bank.count())
	}
}

func TestAddFunds_FromAnotherSite_IsRefused(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/account/add-funds", url.Values{"idem": {formIdem}, "amount": {"25"}}, g.fake.bearer, "Sec-Fetch-Site", "cross-site")
	if rec.Code != http.StatusForbidden || g.bank.count() != 0 {
		t.Fatalf("got %d with %d transfers, want 403 and none", rec.Code, g.bank.count())
	}
}

func TestAccount_AddFundsFormCarriesAFreshKeyEachRender(t *testing.T) {
	g := newRig(t)
	key := regexp.MustCompile(`name="idem" value="([^"]+)"`)
	first := key.FindStringSubmatch(g.get("/account").Body.String())
	second := key.FindStringSubmatch(g.get("/account").Body.String())
	if first == nil || second == nil || first[1] == second[1] {
		t.Fatalf("keys %v and %v, want two different ones", first, second)
	}
}

// usdFixture is an account in usd mode whose activity holds a deposit from the chain under its stored name, in case a
// list ever carries it.
func usdFixture(g *rig) {
	g.fake.account = `{"id":"` + accountID + `","currency":"USD","mode":"usd","posted_minor":12345,"held_minor":2500,"available_minor":9845}`
	g.fake.activity[""] = `{"holds":[],"transactions":[
		{"id":"t1","type":"deposit_usdc","business_date":"2026-12-06","amount_minor":5000,"created_at":"2026-12-06T16:49:00Z"},
		{"id":"t2","type":"deposit_ach","business_date":"2026-12-06","amount_minor":2500,"created_at":"2026-12-06T16:50:00Z"}]}`
	g.fake.address = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
}

func TestAccountView_USDMode_NoCryptoFields(t *testing.T) {
	g := newRig(t)
	usdFixture(g)
	for _, p := range []string{"/account", "/transactions"} {
		body := strings.ToLower(g.get(p).Body.String())
		for _, crypto := range []string{"usdc", "0x", "hash"} {
			if strings.Contains(body, crypto) {
				t.Errorf("%s in usd mode shows %q", p, crypto)
			}
		}
	}
	mustContain(t, g.get("/account").Body.String(), "Show deposit address", "Bank deposit", ">Deposit<")
	for _, c := range g.fake.calls {
		if strings.Contains(c, "deposit-address") {
			t.Errorf("usd mode asked accounts-api %s", c)
		}
	}
}

func TestAccountView_UnknownMode_IsTreatedAsUSD(t *testing.T) {
	g := newRig(t)
	g.fake.address = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	if strings.Contains(g.get("/account").Body.String(), g.fake.address) {
		t.Fatal("an account without a mode must show no address")
	}
}

func TestAccountView_USDCVisible_ShowsTheAddress(t *testing.T) {
	g := newRig(t)
	usdFixture(g)
	g.fake.account = strings.Replace(g.fake.account, `"mode":"usd"`, `"mode":"usdc_visible"`, 1)
	body := g.get("/account").Body.String()
	mustContain(t, body, g.fake.address, "Hide deposit address")
}

func TestAccountView_USDCVisible_AddressUnavailable_KeepsThePage(t *testing.T) {
	g := newRig(t)
	g.fake.account = `{"id":"` + accountID + `","currency":"USD","mode":"usdc_visible","posted_minor":12345,"held_minor":2500,"available_minor":9845}`
	body := g.get("/account").Body.String()
	mustContain(t, body, "$98.45", "could not be loaded")
}

func TestModeSwitch_PatchesTheModeTheFormNames(t *testing.T) {
	g := newRig(t)
	for choice, want := range map[string]string{"show": `{"mode":"usdc_visible"}`, "hide": `{"mode":"usd"}`} {
		g.fake.patches = nil
		rec := g.do("POST", "/account/mode", url.Values{"deposit_address": {choice}}, g.fake.bearer)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" {
			t.Fatalf("%s: got %d to %q, want 303 to /account", choice, rec.Code, rec.Header().Get("Location"))
		}
		if len(g.fake.patches) != 1 || g.fake.patches[0] != want {
			t.Fatalf("%s: patches %v, want [%s]", choice, g.fake.patches, want)
		}
	}
	if rec := g.do("POST", "/account/mode", url.Values{"deposit_address": {"usdc_visible"}}, g.fake.bearer); rec.Code != http.StatusBadRequest || len(g.fake.patches) != 1 {
		t.Fatalf("an unknown choice: got %d with %d patches, want 400 and no new patch", rec.Code, len(g.fake.patches))
	}
}

// submitShowAddress posts the switch's "show" form and names the outcome: where it sends the browser.
func (g *rig) submitShowAddress() (string, error) {
	rec := g.do("POST", "/account/mode", url.Values{"deposit_address": {"show"}}, g.fake.bearer)
	if rec.Code != http.StatusSeeOther {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Location"), nil
}

// onlyShowPatches fails unless every PATCH the switch sent asked for usdc_visible: a toggle would flip it back.
func onlyShowPatches(t *testing.T, g *rig, want int) {
	t.Helper()
	g.fake.mu.Lock()
	defer g.fake.mu.Unlock()
	if len(g.fake.patches) != want {
		t.Fatalf("%d patches, want %d", len(g.fake.patches), want)
	}
	for _, p := range g.fake.patches {
		if p != `{"mode":"usdc_visible"}` {
			t.Fatalf("patch %s, want every one to set usdc_visible", p)
		}
	}
}

func TestModeSwitch_Duplicate(t *testing.T) {
	g := newRig(t)
	idempotencytest.Duplicate(t, g.submitShowAddress)
	onlyShowPatches(t, g, 2)
}

func TestModeSwitch_Concurrent(t *testing.T) {
	g := newRig(t)
	idempotencytest.Concurrent(t, 8, g.submitShowAddress)
	onlyShowPatches(t, g, 8)
}

func TestModeSwitch_ExpiredSession_GoesToLogin(t *testing.T) {
	g := newRig(t)
	g.fake.expired = true
	rec := g.do("POST", "/account/mode", url.Values{"deposit_address": {"show"}}, g.fake.bearer)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("got %d to %q, want 303 to /login", rec.Code, rec.Header().Get("Location"))
	}
}

func TestNew_RejectsABadBankSimURL(t *testing.T) {
	for _, u := range []string{"", "localhost:9161", "ftp://x"} {
		if _, err := web.New(web.Deps{AccountsURL: "http://127.0.0.1:8090", BankSimURL: u}); err == nil {
			t.Errorf("New accepted %q", u)
		}
	}
}
