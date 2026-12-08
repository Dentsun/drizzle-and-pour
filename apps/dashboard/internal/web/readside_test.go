package web_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestTopBar_ShowsDisplayName_FallsBackToEmail(t *testing.T) {
	g := newRig(t)
	g.fake.email = `,"email":"` + testEmail + `","display_name":"Ada L"`
	mustContain(t, g.get("/account").Body.String(), `<span class="who-name">Ada L</span>`)

	g.fake.email = `,"email":"` + testEmail + `"`
	mustContain(t, g.get("/account").Body.String(), `<span class="who-name">`+testEmail+`</span>`)

	g.fake.email = `,"email":"` + testEmail + `","display_name":""`
	mustContain(t, g.get("/account").Body.String(), `<span class="who-name">`+testEmail+`</span>`)

	g.fake.email = `,"email":"` + testEmail + `","display_name":"<b>x</b>"`
	body := g.get("/sub-accounts").Body.String()
	mustContain(t, body, `<span class="who-name">&lt;b&gt;x&lt;/b&gt;</span>`)
	if strings.Contains(body, "<b>x</b>") {
		t.Error("a display name is user input and must be escaped")
	}
}

func TestSignupForm_HasAnOptionalNameField(t *testing.T) {
	g := newRig(t)
	body := g.do("GET", "/signup", nil, "").Body.String()
	mustContain(t, body, `<label class="field" for="display_name">`, `<input type="text" id="display_name" name="display_name"`, `maxlength="100"`, `autocomplete="name"`)
	_, input, _ := strings.Cut(body, `id="display_name"`)
	if tag, _, _ := strings.Cut(input, ">"); strings.Contains(tag, "required") {
		t.Errorf("the name field is optional, got %s", tag)
	}
}

func TestSignup_SendsDisplayName(t *testing.T) {
	g := newRig(t)
	g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "display_name": {"  Ada  "}, "idem": {"named"}}, "")
	g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "display_name": {"   "}, "idem": {"blank"}}, "")
	g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "idem": {"absent"}}, "")
	if len(g.fake.signUps) != 3 {
		t.Fatalf("%d sign-ups reached accounts-api, want 3", len(g.fake.signUps))
	}
	if !strings.Contains(g.fake.signUps[0], `"display_name":"Ada"`) {
		t.Errorf("sign-up body %s, want the trimmed name", g.fake.signUps[0])
	}
	for _, body := range g.fake.signUps[1:] {
		if strings.Contains(body, "display_name") {
			t.Errorf("sign-up body %s, want no display_name key when the field is empty", body)
		}
	}
}

func TestSignup_InvalidDisplayName_ShowsMessage(t *testing.T) {
	g := newRig(t)
	rec := g.do("POST", "/signup", url.Values{"email": {testEmail}, "password": {testPassword}, "display_name": {badDisplayName}, "idem": {"bad"}}, "")
	if rec.Code != http.StatusOK || sessionCookie(rec) != nil {
		t.Fatalf("got %d with cookie %v, want the form and no session", rec.Code, sessionCookie(rec))
	}
	mustContain(t, rec.Body.String(), "Use a name of 1 to 100 characters, or leave it empty.", `value="`+badDisplayName+`"`, `value="`+testEmail+`"`)
	if strings.Contains(rec.Body.String(), "could not be reached") {
		t.Error("a refused name is not a server problem")
	}
}

// Newest first, as accounts-api lists them. Alpha and Delta tie on last use (today 17:04) and on the count.
const activeSubaccounts = `{"subaccounts":[
	{"id":"a1","name":"Alpha","status":"active","balance":{"posted_minor":100,"held_minor":0,"available_minor":100},"last_used_at":"2026-12-06T17:04:00Z","transactions_7d":2,"card":{"last4":"4242","status":"active"}},
	{"id":"a2","name":"Bravo","status":"active","balance":{"posted_minor":900,"held_minor":0,"available_minor":900},"transactions_7d":0},
	{"id":"a3","name":"Charlie","status":"active","balance":{"posted_minor":500,"held_minor":0,"available_minor":500},"last_used_at":"2026-12-05T10:00:00Z","transactions_7d":28,"card":{"last4":"1111","status":"frozen"}},
	{"id":"a4","name":"Delta","status":"active","balance":{"posted_minor":300,"held_minor":0,"available_minor":300},"last_used_at":"2026-12-06T17:04:00Z","transactions_7d":2}]}`

func names(order ...string) []string {
	out := make([]string, len(order))
	for i, n := range order {
		out[i] = `<span class="name">` + n + `</span>`
	}
	return out
}

func TestSubaccounts_SortRecentAndActive(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = activeSubaccounts
	for _, page := range []string{"/account", "/sub-accounts"} {
		recent := g.get(page + "?sort=recent").Body.String()
		active := g.get(page + "?sort=active").Body.String()
		for _, c := range []struct {
			sort, body string
			order      []string
		}{
			{"recent", recent, names("Alpha", "Delta", "Charlie", "Bravo")}, // last used first, ties newest first, never used last
			{"active", active, names("Charlie", "Alpha", "Delta", "Bravo")}, // by count, ties newest first
		} {
			for i := 1; i < len(c.order); i++ {
				before(t, c.body, c.order[i-1], c.order[i])
			}
			mustContain(t, c.body, `id="sort-`+c.sort+`"`)
			if strings.Count(c.body, `aria-current="true"`) < 1 {
				t.Errorf("%s sort=%s: no control is marked as the current one", page, c.sort)
			}
		}
	}
	mustContain(t, g.get("/sub-accounts").Body.String(), ">Recently used</a>", ">Most active</a>")
	mustContain(t, g.get("/account").Body.String(), ">Recent</a>", ">Most active</a>")
}

func TestAccount_ShelfFoot_UsedOrTransactionsThisWeek(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = activeSubaccounts
	used := g.get("/account").Body.String()
	mustContain(t, used, "Used Today, 17:04", "Used Yesterday, 10:00", "Not used yet")
	if strings.Contains(used, "transactions this week") {
		t.Error("the foot names the count only when the sort is Most active")
	}

	g.fake.subaccounts[""] = `{"subaccounts":[
		{"id":"a1","name":"One","status":"active","transactions_7d":1},
		{"id":"a2","name":"Many","status":"active","transactions_7d":28},
		{"id":"a3","name":"None","status":"active","transactions_7d":0}]}`
	active := g.get("/account?sort=active").Body.String()
	mustContain(t, active, "1 transaction this week", "28 transactions this week", "0 transactions this week")
	if strings.Contains(active, "1 transactions") {
		t.Error("one transaction is singular")
	}
}

func TestSubaccounts_CardLastFourShown(t *testing.T) {
	g := newRig(t)
	g.fake.subaccounts[""] = activeSubaccounts
	for _, page := range []string{"/account", "/sub-accounts"} {
		body := g.get(page).Body.String()
		mustContain(t, body, `<span class="t-code">•••• 4242</span>`, `<span class="t-code">•••• 1111</span>`)
		if n := strings.Count(body, "••••"); n != 2 {
			t.Errorf("%s shows %d card numbers, want 2: a sub-account with no card shows none", page, n)
		}
	}
}

func TestActivityRows_MerchantTitle_FallsBackToType(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[
		{"id":"h1","lifecycle_id":"LC-1","held_minor":450,"expires_at":"2026-12-12T18:00:00Z","created_at":"2026-12-06T17:04:00Z","merchant_name":"CORNER COFFEE SF"},
		{"id":"h2","lifecycle_id":"LC-2","held_minor":100,"expires_at":"2026-12-12T18:00:00Z","created_at":"2026-12-06T17:03:00Z"}],
		"transactions":[
		{"id":"t1","type":"clearing","business_date":"2026-12-06","amount_minor":-1200,"created_at":"2026-12-06T16:49:00Z","merchant_name":"BOOKS INC"},
		{"id":"t2","type":"capture","business_date":"2026-12-06","amount_minor":-800,"created_at":"2026-12-06T16:40:00Z","merchant_name":"<i>BAR</i>"},
		{"id":"t3","type":"refund","business_date":"2026-12-06","amount_minor":500,"created_at":"2026-12-06T16:30:00Z","merchant_name":"BOOKS INC"},
		{"id":"t4","type":"refund","business_date":"2026-12-06","amount_minor":300,"created_at":"2026-12-06T16:20:00Z"},
		{"id":"t5","type":"capture","business_date":"2026-12-06","amount_minor":-200,"created_at":"2026-12-06T16:10:00Z"},
		{"id":"t6","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-2500,"created_at":"2026-12-06T16:00:00Z","subaccount_id":"a1"},
		{"id":"t7","type":"adjustment","business_date":"2026-12-06","amount_minor":100,"created_at":"2026-12-06T15:50:00Z","merchant_name":"IGNORED"}]}`
	body := g.get("/transactions").Body.String()
	mustContain(t, body,
		`<span class="name">CORNER COFFEE SF</span>`, `<span class="name">BOOKS INC</span>`, `<span class="name">&lt;i&gt;BAR&lt;/i&gt;</span>`,
		`<span class="name">Refund from BOOKS INC</span>`, `<span class="name">Refund</span>`, `<span class="name">Moved to a sub-account</span>`, `<span class="name">Adjustment</span>`)
	if n := strings.Count(body, `<span class="name">Card payment</span>`); n != 2 {
		t.Errorf("%d rows titled Card payment, want the hold and the capture that name no merchant", n)
	}
	if strings.Contains(body, "<i>BAR</i>") {
		t.Error("a merchant name is network input and must be escaped")
	}
}
