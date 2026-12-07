//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

func signUpBody(email, displayName string) string {
	b, _ := json.Marshal(map[string]string{"email": email, "password": testPassword, "display_name": displayName}) //nolint:gosec // a test request body
	return string(b)
}

func (e *env) storedDisplayName(t *testing.T, email string) *string {
	t.Helper()
	var name *string
	if err := e.db.Owner.QueryRow(t.Context(), "select display_name from customers where email = $1", email).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestDisplayName_OptionalAndLength(t *testing.T) {
	e := newEnv(t)
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "absent", credentials("absent@example.com", testPassword))
	if got := e.storedDisplayName(t, "absent@example.com"); got != nil {
		t.Errorf("a sign-up with no name stored %q, want null", *got)
	}
	for i, tc := range []struct {
		name   string
		want   int
		stored string
	}{
		{"", http.StatusUnprocessableEntity, ""},
		{"   ", http.StatusUnprocessableEntity, ""},
		{strings.Repeat("é", 100), http.StatusCreated, strings.Repeat("é", 100)}, // 200 bytes, 100 runes
		{strings.Repeat("é", 101), http.StatusUnprocessableEntity, ""},
		{"  Ada  ", http.StatusCreated, "Ada"},
		{"Ada\u0007", http.StatusUnprocessableEntity, ""},
		{"Ada\u202eLovelace", http.StatusUnprocessableEntity, ""}, // a bidi override
	} {
		email := fmt.Sprintf("name%d@example.com", i)
		status, body, err := e.do("POST", "/v1/customers", "", fmt.Sprintf("name-%d", i), signUpBody(email, tc.name))
		if err != nil || status != tc.want {
			t.Fatalf("name %q: %d %s (%v), want %d", tc.name, status, body, err, tc.want)
		}
		if tc.want == http.StatusUnprocessableEntity {
			if !strings.Contains(body, `"invalid_display_name"`) {
				t.Errorf("name %q: body %s, want reason invalid_display_name", tc.name, body)
			}
			if n := e.count(t, "customers where email = '"+email+"'"); n != 0 {
				t.Errorf("name %q: a refused sign-up left %d customers behind", tc.name, n)
			}
			continue
		}
		var c api.Customer
		if err := json.Unmarshal([]byte(body), &c); err != nil || c.DisplayName == nil || *c.DisplayName != tc.stored {
			t.Errorf("name %q: reply %s (%v), want display_name %q", tc.name, body, err, tc.stored)
		}
		if got := e.storedDisplayName(t, email); got == nil || *got != tc.stored {
			t.Errorf("name %q: stored %v, want %q", tc.name, got, tc.stored)
		}
	}
}

func TestDisplayName_RefusedSignUp_KeyStaysFree(t *testing.T) {
	e := newEnv(t)
	e.mustDo(t, http.StatusUnprocessableEntity, "POST", "/v1/customers", "", "k", signUpBody("a@example.com", "  "))
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "k", signUpBody("a@example.com", "Ada"))
}

func TestDisplayName_SameKeyDifferentName_Conflict(t *testing.T) {
	e := newEnv(t)
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "k", signUpBody("a@example.com", "Ada"))
	for _, body := range []string{signUpBody("a@example.com", "Grace"), credentials("a@example.com", testPassword)} {
		got := e.mustDo(t, http.StatusConflict, "POST", "/v1/customers", "", "k", body)
		if !strings.Contains(got, `"idempotency_conflict"`) {
			t.Errorf("body %s, want reason idempotency_conflict", got)
		}
	}
	// The same name, written with spaces around it, is the same request.
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "k", signUpBody("a@example.com", " Ada "))
}

func TestDisplayName_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, func() (string, error) { return signUpNamedCall(e, "dup", "dup@example.com", "Ada") })
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 {
		t.Fatalf("a repeated key made %d customers, %d accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"))
	}
}

func TestDisplayName_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	idempotencytest.Concurrent(t, 8, func() (string, error) { return signUpNamedCall(e, "conc", "conc@example.com", "Ada") })
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 {
		t.Fatalf("concurrent requests with one key made %d customers, %d accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"))
	}
}

func signUpNamedCall(e *env, key, email, name string) (string, error) {
	status, body, err := e.do("POST", "/v1/customers", "", key, signUpBody(email, name))
	if err != nil || status != http.StatusCreated {
		return "", errStatus(status, body, err)
	}
	return body, nil
}

func TestMe_ReturnsDisplayNameOrNull(t *testing.T) {
	e := newEnv(t)
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "named", signUpBody("named@example.com", "Ada"))
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "plain", credentials("plain@example.com", testPassword))

	var me api.Me
	body := e.mustDo(t, http.StatusOK, "GET", "/v1/me", e.login(t, "named@example.com"), "", "")
	if err := json.Unmarshal([]byte(body), &me); err != nil || me.DisplayName == nil || *me.DisplayName != "Ada" {
		t.Errorf("me = %s (%v), want display_name Ada", body, err)
	}
	if body := e.mustDo(t, http.StatusOK, "GET", "/v1/me", e.login(t, "plain@example.com"), "", ""); strings.Contains(body, "display_name") {
		t.Errorf("me = %s, want no display_name key when none was given", body)
	}

	token := e.clientToken(t, e.createClient(t, customer{Token: e.login(t, "named@example.com")}, "c1", clientBody))
	if body := e.mustDo(t, http.StatusOK, "GET", "/v1/me", token, "", ""); strings.Contains(body, "display_name") {
		t.Errorf("client me = %s, want no display_name key for a client token", body)
	}
}

func TestSubaccounts_CardSummary_NoNumber(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	created := e.openCardLast4(t, a)

	check := func(where string, got api.Subaccount, raw, wantLast4 string) {
		t.Helper()
		if got.Card == nil || got.Card.Last4 != wantLast4 || got.Card.Status != api.CardSummaryStatusActive {
			t.Errorf("%s: card = %+v, want last4 %s and active", where, got.Card, wantLast4)
		}
		for _, banned := range []string{`"number"`, `"pan`} {
			if strings.Contains(raw, banned) {
				t.Errorf("%s: JSON %s holds %s; a card summary never carries the number", where, raw, banned)
			}
		}
	}
	rawList := e.mustDo(t, http.StatusOK, "GET", subaccountsPath(c), c.Token, "", "")
	var list api.SubaccountList
	if err := json.Unmarshal([]byte(rawList), &list); err != nil || len(list.Subaccounts) != 1 {
		t.Fatalf("list %s (%v)", rawList, err)
	}
	check("list", list.Subaccounts[0], rawList, created)
	rawGet := e.mustDo(t, http.StatusOK, "GET", subaccountPath(a), c.Token, "", "")
	check("get", e.getSubaccount(t, c, a), rawGet, created)

	var replaced api.Card
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", movePath(a, "card"), c.Token, "replace-1", "")), &replaced); err != nil {
		t.Fatal(err)
	}
	rawGet = e.mustDo(t, http.StatusOK, "GET", subaccountPath(a), c.Token, "", "")
	check("get after replace", e.getSubaccount(t, c, a), rawGet, replaced.Last4)

	// The create reply carries no summary: that read is for GET and the list.
	if created := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Second","reference":"bot-2"}`); created.Subaccount.Card != nil || created.Subaccount.Transactions7d != nil {
		t.Errorf("create reply = %+v, want no card summary or count on it", created.Subaccount)
	}
}

func (e *env) openCardLast4(t *testing.T, a api.Subaccount) string {
	t.Helper()
	var last4 string
	if err := e.db.Owner.QueryRow(t.Context(), "select last4 from cards where subaccount_id = $1 and status <> 'closed'", a.Id).Scan(&last4); err != nil {
		t.Fatal(err)
	}
	return last4
}

func (e *env) seedActivity(t *testing.T, a api.Subaccount, day string, transactions int, lastUsed time.Time) {
	t.Helper()
	if _, err := e.db.Owner.Exec(t.Context(),
		"insert into subaccount_activity (subaccount_id, day, transactions, last_used_at) values ($1, $2::date, $3, $4)", a.Id, day, transactions, lastUsed); err != nil {
		t.Fatal(err)
	}
}

func TestSubaccounts_LastUsedAndSevenDayCount(t *testing.T) {
	e := newEnv(t) // the clock reads 2026-12-05 12:00 UTC, so the seven days are 11-29 to 12-05
	c := e.funded(t, "alice", 10000)
	used := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Used","reference":"used"}`).Subaccount
	unused := e.createSubaccount(t, http.StatusCreated, c, `{"name":"Unused","reference":"unused"}`).Subaccount
	latest := time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)
	e.seedActivity(t, used, "2026-12-05", 3, latest)
	e.seedActivity(t, used, "2026-11-29", 2, time.Date(2026, 11, 29, 0, 0, 5, 0, time.UTC))
	e.seedActivity(t, used, "2026-11-28", 5, time.Date(2026, 11, 28, 23, 59, 59, 0, time.UTC))

	check := func(where string, got api.Subaccount, wantUsed bool) {
		t.Helper()
		if got.Transactions7d == nil {
			t.Fatalf("%s: no transactions_7d", where)
		}
		if wantUsed {
			if *got.Transactions7d != 5 || got.LastUsedAt == nil || !got.LastUsedAt.Equal(latest) {
				t.Errorf("%s: %d transactions, last used %v; want 5 (today and today-6, not today-7) and %v", where, *got.Transactions7d, got.LastUsedAt, latest)
			}
			return
		}
		if *got.Transactions7d != 0 || got.LastUsedAt != nil {
			t.Errorf("%s: %d transactions, last used %v; want 0 and no last_used_at", where, *got.Transactions7d, got.LastUsedAt)
		}
	}
	var list api.SubaccountList
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", subaccountsPath(c), c.Token, "", "")), &list); err != nil || len(list.Subaccounts) != 2 {
		t.Fatalf("list %+v (%v)", list, err)
	}
	for _, s := range list.Subaccounts {
		check("list "+s.Name, s, s.Id == used.Id)
	}
	check("get used", e.getSubaccount(t, c, used), true)
	check("get unused", e.getSubaccount(t, c, unused), false)
	if body := e.mustDo(t, http.StatusOK, "GET", subaccountPath(unused), c.Token, "", ""); strings.Contains(body, "last_used_at") {
		t.Errorf("never-used GET = %s, want no last_used_at key", body)
	}
}

// label stores a merchant label the way the card-event consumer does.
func (e *env) label(t *testing.T, lifecycle, merchant string) {
	t.Helper()
	if _, err := e.db.Owner.Exec(t.Context(), "insert into transaction_labels (lifecycle_id, merchant_name) values ($1, $2)", lifecycle, merchant); err != nil {
		t.Fatal(err)
	}
}

func (e *env) postClearing(t *testing.T, code, lifecycle string, minor int64) {
	t.Helper()
	ref, err := structpb.NewStruct(map[string]any{"lifecycle_id": lifecycle})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ledger.PostTransaction(t.Context(), &ledgerv1.PostTransactionRequest{
		IdempotencyKey: "clearing-" + lifecycle, Type: "clearing", BusinessDate: "2026-12-05", Reference: ref,
		Entries: []*ledgerv1.Entry{
			{AccountCode: code, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: minor},
			{AccountCode: "settlement_usdc", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: minor},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) activity(t *testing.T, c customer, path string) (api.ActivityPage, string) {
	t.Helper()
	raw := e.mustDo(t, http.StatusOK, "GET", path, c.Token, "", "")
	var page api.ActivityPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	return page, raw
}

func TestTransactions_MerchantNameFromCardEvent(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.label(t, "000000000000042", "CORNER COFFEE SF")
	e.ledger.Hold(t, subCode(c, a), "000000000000042", 300) // the hold and the clearing of one lifecycle both name the merchant
	e.postClearing(t, subCode(c, a), "000000000000042", 300)
	e.postClearing(t, subCode(c, a), "000000000000044", 100) // no label

	page, _ := e.activity(t, c, subaccountPath(a)+"/transactions")
	if len(page.Holds) != 1 || page.Holds[0].MerchantName == nil || *page.Holds[0].MerchantName != "CORNER COFFEE SF" {
		t.Errorf("holds = %+v, want the hold to carry CORNER COFFEE SF", page.Holds)
	}
	named, unnamed := 0, 0
	for _, tx := range page.Transactions {
		switch {
		case tx.Type != "clearing":
		case tx.MerchantName != nil && *tx.MerchantName == "CORNER COFFEE SF":
			named++
		case tx.MerchantName == nil:
			unnamed++
		}
	}
	if named != 1 || unnamed != 1 {
		t.Errorf("transactions = %+v, want one clearing named CORNER COFFEE SF and one with no name", page.Transactions)
	}
}

func TestTransactions_NoLabel_FallsBackToPostingTitle(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice")
	e.ledger.Hold(t, subCode(c, a), "000000000000050", 300)
	e.postClearing(t, subCode(c, a), "000000000000051", 150)
	e.label(t, "000000000000052", "") // an event with no merchant name stores an empty label

	e.postClearing(t, subCode(c, a), "000000000000052", 10)
	page, raw := e.activity(t, c, subaccountPath(a)+"/transactions")
	if strings.Contains(raw, "merchant_name") {
		t.Errorf("activity = %s, want no merchant_name key without a label or with an empty one", raw)
	}
	clearings := 0
	for _, tx := range page.Transactions {
		if tx.Type == "clearing" {
			clearings++
		}
	}
	if len(page.Holds) != 1 || clearings != 2 {
		t.Errorf("activity = %+v, want the unlabelled rows listed with their types unchanged", page)
	}
}

func TestTransactions_SubaccountIDFromAllocationReference(t *testing.T) {
	e := newEnv(t)
	c, a := e.botFor(t, "alice") // the opening allocation of 2000 names the sub-account in its reference
	e.mustDo(t, http.StatusCreated, "POST", movePath(a, "returns"), c.Token, "r1", `{"amount_minor":500}`)
	e.ledger.Fund(t, c.Code, 100) // a deposit names no sub-account

	for _, path := range []string{"/v1/accounts/" + c.AccountID.String() + "/transactions", subaccountPath(a) + "/transactions"} {
		page, _ := e.activity(t, c, path)
		moves := 0
		for _, tx := range page.Transactions {
			switch tx.Type {
			case "subaccount_allocate", "subaccount_return":
				moves++
				if tx.SubaccountId == nil || *tx.SubaccountId != a.Id {
					t.Errorf("%s: %s has subaccount_id %v, want %v", path, tx.Type, tx.SubaccountId, a.Id)
				}
			default:
				if tx.SubaccountId != nil {
					t.Errorf("%s: %s has subaccount_id %v, want none", path, tx.Type, tx.SubaccountId)
				}
			}
		}
		if moves != 2 {
			t.Errorf("%s: %d moves listed, want the allocation and the return", path, moves)
		}
	}
}
