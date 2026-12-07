//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/bank"
)

// testWebhookSecret is the bank webhook secret the test server runs with.
const testWebhookSecret = "bank-webhook-secret-for-tests" //nolint:gosec // a test-only secret

func depositBody(id string, account uuid.UUID, minor int64) string {
	return fmt.Sprintf(`{"type":"deposit","bank_transfer_id":%q,"account_id":%q,"amount_minor":%d}`, id, account, minor)
}

func returnBody(id, of string, minor int64) string {
	return fmt.Sprintf(`{"type":"return","return_id":%q,"return_of":%q,"amount_minor":%d}`, id, of, minor)
}

// webhookAs posts body to the bank webhook with signature as X-Drizzle-Signature (none when empty).
func (e *env) webhookAs(t *testing.T, body, signature string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", e.url+"/v1/webhooks/bank", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if signature != "" {
		req.Header.Set("X-Drizzle-Signature", signature)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reply struct{ Status, Reason string }
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	return resp.StatusCode, reply.Status + reply.Reason
}

// webhook posts body signed with the test secret and returns the status code and the reply's status or reason.
func (e *env) webhook(t *testing.T, body string) (int, string) {
	t.Helper()
	return e.webhookAs(t, body, bank.Sign([]byte(testWebhookSecret), []byte(body)))
}

func (e *env) mustWebhook(t *testing.T, body string, wantCode int, want string) {
	t.Helper()
	if code, got := e.webhook(t, body); code != wantCode || got != want {
		t.Fatalf("webhook %s = %d %s, want %d %s", body, code, got, wantCode, want)
	}
}

// replies collects webhook replies from parallel calls; the call reports only the code, since the first delivery says
// applied and every repeat duplicate.
type replies struct {
	mu  sync.Mutex
	got []string
}

func (r *replies) call(e *env, t *testing.T, body string) func() (string, error) {
	return func() (string, error) {
		code, status := e.webhook(t, body)
		r.mu.Lock()
		r.got = append(r.got, status)
		r.mu.Unlock()
		return fmt.Sprint(code), nil
	}
}

func (r *replies) count(status string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.got {
		if s == status {
			n++
		}
	}
	return n
}

// expectOneCredit checks the account was credited minor exactly once and the transfer is one applied row with one event.
func (e *env) expectOneCredit(t *testing.T, c customer, id string, minor int64) {
	t.Helper()
	if n, posted := e.ledger.PostCount("deposit_ach"), e.ledger.PostedBalance(t, c.Code); n != 1 || posted != minor {
		t.Fatalf("%d deposit_ach postings, posted %d; want 1 and %d", n, posted, minor)
	}
	var status string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from bank_transfers where bank_transfer_id = $1", id).Scan(&status); err != nil || status != "applied" || e.count(t, "bank_transfers") != 1 {
		t.Fatalf("bank transfer %s: status %q (%v), %d rows; want one applied", id, status, err, e.count(t, "bank_transfers"))
	}
	if n := len(e.eventsOfType(t, "bank_transfer.applied")); n != 1 {
		t.Fatalf("%d bank_transfer.applied events, want 1", n)
	}
}

func TestWebhookBank_Duplicate_OneCredit(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	var r replies
	idempotencytest.Duplicate(t, r.call(e, t, depositBody("bt_dup", c.AccountID, 10000)))
	if r.count("applied") != 1 || r.count("duplicate") != 1 {
		t.Fatalf("replies %v, want applied then duplicate", r.got)
	}
	e.expectOneCredit(t, c, "bt_dup", 10000)
}

func TestWebhookBank_Concurrent_OneCredit(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	var r replies
	idempotencytest.Concurrent(t, 8, r.call(e, t, depositBody("bt_conc", c.AccountID, 10000)))
	if r.count("applied") != 1 || r.count("duplicate") != 7 {
		t.Fatalf("replies %v, want one applied and seven duplicate", r.got)
	}
	e.expectOneCredit(t, c, "bt_conc", 10000)
}

func TestWebhookBank_BadSignature_Refused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	body := depositBody("bt_forged", c.AccountID, 10000)
	good := bank.Sign([]byte(testWebhookSecret), []byte(body))
	for name, sig := range map[string]string{
		"missing":       "",
		"other secret":  bank.Sign([]byte("not-the-webhook-secret"), []byte(body)),
		"other body":    bank.Sign([]byte(testWebhookSecret), []byte(depositBody("bt_other", c.AccountID, 1))),
		"no prefix":     strings.TrimPrefix(good, "sha256="),
		"wrong scheme":  "sha1=" + strings.TrimPrefix(good, "sha256="),
		"bearer header": "Bearer " + c.Token,
	} {
		if code, reason := e.webhookAs(t, body, sig); code != http.StatusUnauthorized || reason != "invalid_signature" {
			t.Errorf("%s: %d %s, want 401 invalid_signature", name, code, reason)
		}
	}
	if e.count(t, "bank_transfers") != 0 || e.ledger.PostCount("deposit_ach") != 0 || e.count(t, "outbox where event_type = 'bank_transfer.applied'") != 0 {
		t.Fatal("a refused webhook wrote a row, a posting or an event")
	}
}

func TestWebhookBank_UnknownReturn_Refused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, returnBody("ret_1", "bt_never_sent", 10000), http.StatusUnprocessableEntity, "unknown_transfer")

	// A deposit whose posting failed is recorded but not applied, so its return waits for it like an unknown one.
	e.ledger.FailNextPost(codes.Unavailable)
	e.mustWebhook(t, depositBody("bt_late", c.AccountID, 10000), http.StatusServiceUnavailable, "ledger_unavailable")
	e.mustWebhook(t, returnBody("ret_2", "bt_late", 10000), http.StatusUnprocessableEntity, "unknown_transfer")
	if e.count(t, "bank_transfers where kind = 'return'") != 0 || e.ledger.PostCount("ach_return") != 0 {
		t.Fatal("a refused return wrote a row or a posting")
	}
}

// The bank's next delivery finishes a deposit whose ledger posting failed: the row written first is found and applied.
func TestWebhookBank_LedgerDown_RedeliveryApplies(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	body := depositBody("bt_retry", c.AccountID, 10000)
	e.ledger.FailNextPost(codes.Unavailable)
	e.mustWebhook(t, body, http.StatusServiceUnavailable, "ledger_unavailable")
	var status string
	if err := e.db.Owner.QueryRow(t.Context(), "select status from bank_transfers where bank_transfer_id = 'bt_retry'").Scan(&status); err != nil || status != "planned" {
		t.Fatalf("after the failed posting the row is %q (%v), want planned", status, err)
	}
	e.mustWebhook(t, body, http.StatusOK, "applied")
	e.mustWebhook(t, body, http.StatusOK, "duplicate")
	e.expectOneCredit(t, c, "bt_retry", 10000)
}

func TestWebhookBank_ReturnExceedsDeposit_Refused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	// The bank returns the whole transfer, so any other amount is refused, more or less.
	for _, minor := range []int64{10001, 9999} {
		e.mustWebhook(t, returnBody(fmt.Sprint("ret_", minor), "bt_1", minor), http.StatusUnprocessableEntity, "amount_mismatch")
	}
	if e.ledger.PostCount("ach_return") != 0 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatal("a refused return reached the ledger")
	}
}

func TestWebhookBank_SecondReturnOfOneDeposit_Refused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var got []string
	for i := range 8 {
		wg.Go(func() {
			code, status := e.webhook(t, returnBody(fmt.Sprint("ret_", i), "bt_1", 10000))
			mu.Lock()
			got = append(got, fmt.Sprint(code, " ", status))
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(got)
	want := []string{"200 applied", "422 already_returned", "422 already_returned", "422 already_returned", "422 already_returned", "422 already_returned", "422 already_returned", "422 already_returned"}
	if !slices.Equal(got, want) {
		t.Fatalf("eight returns of one deposit = %v, want one applied and the rest already_returned", got)
	}
	if e.ledger.PostCount("ach_return") != 1 || e.ledger.PostedBalance(t, c.Code) != 0 {
		t.Fatalf("%d ach_return postings, posted %d; want 1 and 0", e.ledger.PostCount("ach_return"), e.ledger.PostedBalance(t, c.Code))
	}
}

func TestWebhookBank_UnknownAccount_Refused(t *testing.T) {
	e := newEnv(t)
	e.mustWebhook(t, depositBody("bt_nobody", uuid.New(), 10000), http.StatusUnprocessableEntity, "unknown_account")
	if e.count(t, "bank_transfers") != 0 || e.ledger.PostCount("deposit_ach") != 0 {
		t.Fatal("a deposit for no account wrote a row or a posting")
	}
}

func TestWebhookBank_Malformed_Refused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, `{"type":"wire"}`, http.StatusBadRequest, "invalid_request")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 0), http.StatusBadRequest, "invalid_request")
	// One bank ID is one message: the same ID with another amount is not a repeat.
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 20000), http.StatusBadRequest, "invalid_request")
	if e.ledger.PostCount("deposit_ach") != 1 || e.ledger.PostedBalance(t, c.Code) != 10000 {
		t.Fatal("a malformed webhook reached the ledger")
	}
}

func TestACHDeposit_SentTwice_CreditsOnce(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	body := depositBody("bt_twice", c.AccountID, 10000)
	e.mustWebhook(t, body, http.StatusOK, "applied")
	e.mustWebhook(t, body, http.StatusOK, "duplicate")
	var page api.ActivityPage
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/accounts/"+c.AccountID.String()+"/transactions", c.Token, "", "")), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Transactions) != 1 || page.Transactions[0].Type != "deposit_ach" || page.Transactions[0].AmountMinor != 10000 {
		t.Fatalf("activity %+v, want one deposit_ach of 10000", page.Transactions)
	}
	e.expectOneCredit(t, c, "bt_twice", 10000)
}

func TestACHDeposit_PostsBankCashAndCustomer(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 12345), http.StatusOK, "applied")
	tx := e.ledger.PostedByKey("ach:bt_1")
	if tx == nil || tx.Type != "deposit_ach" {
		t.Fatalf("posting under ach:bt_1 = %v, want a deposit_ach", tx)
	}
	wantEntries := []string{"bank_cash DIRECTION_DEBIT 12345", c.Code + " DIRECTION_CREDIT 12345"}
	if got := entryStrings(tx); !slices.Equal(got, wantEntries) {
		t.Fatalf("entries %v, want %v", got, wantEntries)
	}
	if cash, posted := e.ledger.SystemBalance("bank_cash"), e.ledger.PostedBalance(t, c.Code); cash != 12345 || posted != 12345 {
		t.Fatalf("bank_cash %d, customer %d; want 12345 each", cash, posted)
	}
}

func entryStrings(tx *ledgerv1.Transaction) []string {
	var out []string
	for _, en := range tx.GetEntries() {
		out = append(out, fmt.Sprint(en.GetAccountCode(), " ", en.GetDirection(), " ", en.GetAmountMinor()))
	}
	return out
}

func TestACHReturn_Duplicate_OneReversal(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	var r replies
	idempotencytest.Duplicate(t, r.call(e, t, returnBody("ret_1", "bt_1", 10000)))
	if r.count("applied") != 1 || r.count("duplicate") != 1 {
		t.Fatalf("replies %v, want applied then duplicate", r.got)
	}
	tx := e.ledger.PostedByKey("achr:ret_1")
	wantEntries := []string{c.Code + " DIRECTION_DEBIT 10000", "bank_cash DIRECTION_CREDIT 10000"}
	if n := e.ledger.PostCount("ach_return"); n != 1 || tx == nil || !slices.Equal(entryStrings(tx), wantEntries) {
		t.Fatalf("%d ach_return postings, under achr:ret_1 %v; want one reversing the deposit", n, tx)
	}
	if cash, posted := e.ledger.SystemBalance("bank_cash"), e.ledger.PostedBalance(t, c.Code); cash != 0 || posted != 0 {
		t.Fatalf("bank_cash %d, customer %d; want 0 each", cash, posted)
	}
}

func TestACHReturn_Concurrent_OneReversal(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	var r replies
	idempotencytest.Concurrent(t, 8, r.call(e, t, returnBody("ret_1", "bt_1", 10000)))
	if r.count("applied") != 1 || r.count("duplicate") != 7 || e.ledger.PostCount("ach_return") != 1 {
		t.Fatalf("replies %v with %d ach_return postings, want one applied, seven duplicate and one posting", r.got, e.ledger.PostCount("ach_return"))
	}
}

func (e *env) account(t *testing.T, c customer) (api.Account, map[string]any) {
	t.Helper()
	body := e.mustDo(t, http.StatusOK, "GET", "/v1/accounts/"+c.AccountID.String(), c.Token, "", "")
	var a api.Account
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	return a, raw
}

// A return after a tap takes available below zero: it is applied, and the read and the event say overdrawn.
func TestACHReturn_LeavesNegative_FlaggedOverdrawn(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.mustWebhook(t, depositBody("bt_1", c.AccountID, 10000), http.StatusOK, "applied")
	e.ledger.Hold(t, c.Code, "tap-1", 6000)
	e.mustWebhook(t, returnBody("ret_1", "bt_1", 10000), http.StatusOK, "applied")
	if a, _ := e.account(t, c); a.AvailableMinor != -6000 || !a.Overdrawn {
		t.Fatalf("account after the return: available %d, overdrawn %v; want -6000 and true", a.AvailableMinor, a.Overdrawn)
	}
	events := e.eventsOfType(t, "bank_transfer.applied")
	if len(events) != 2 {
		t.Fatalf("%d bank_transfer.applied events, want 2", len(events))
	}
	var deposit, ret eventsv1.BankTransferApplied
	events[0].payload(t, &deposit)
	events[1].payload(t, &ret)
	if deposit.Overdrawn || !ret.Overdrawn || ret.Kind != "return" || ret.AccountId != c.AccountID.String() {
		t.Fatalf("events %v then %v, want the deposit not overdrawn and the return overdrawn", &deposit, &ret)
	}
}

func TestAccountRead_OverdrawnDerivedFromAvailable(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	check := func(step string, wantAvailable int64, want bool) {
		t.Helper()
		if a, _ := e.account(t, c); a.AvailableMinor != wantAvailable || a.Overdrawn != want {
			t.Fatalf("%s: available %d, overdrawn %v; want %d and %v", step, a.AvailableMinor, a.Overdrawn, wantAvailable, want)
		}
	}
	check("new account", 0, false)
	e.ledger.Fund(t, c.Code, 100)
	e.ledger.Hold(t, c.Code, "tap-1", 150)
	check("held beyond posted", -50, true)
	e.ledger.EndHolds(t, c.Code)
	check("hold ended", 100, false)
}

// Allowance reads this shape: the only change is one added boolean.
func TestAccountRead_ShapeUnchangedExceptOverdrawn(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	_, raw := e.account(t, c)
	var keys []string
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"available_minor", "currency", "customer_id", "funding_source", "held_minor", "id", "mode", "overdrawn", "posted_minor", "status"}
	if !slices.Equal(keys, want) {
		t.Fatalf("account fields %v, want %v", keys, want)
	}
	if _, ok := raw["overdrawn"].(bool); !ok {
		t.Fatalf("overdrawn = %#v, want a boolean", raw["overdrawn"])
	}
	for _, k := range []string{"posted_minor", "held_minor", "available_minor"} {
		if _, ok := raw[k].(float64); !ok {
			t.Fatalf("%s = %#v, want a number", k, raw[k])
		}
	}
}

func TestOutbox_BankTransferApplied_OnePerTransfer(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	for range 2 {
		e.webhook(t, depositBody("bt_1", c.AccountID, 10000))
		e.webhook(t, returnBody("ret_1", "bt_1", 10000))
	}
	events := e.eventsOfType(t, "bank_transfer.applied")
	if len(events) != 2 {
		t.Fatalf("%d bank_transfer.applied events, want one per transfer", len(events))
	}
	want := []*eventsv1.BankTransferApplied{
		{BankTransferId: "bt_1", AccountId: c.AccountID.String(), Kind: "deposit", AmountMinor: 10000},
		{BankTransferId: "ret_1", AccountId: c.AccountID.String(), Kind: "return", AmountMinor: 10000},
	}
	for i, ev := range events {
		var got eventsv1.BankTransferApplied
		ev.payload(t, &got)
		if ev.Aggregate != "bank" || ev.Key != want[i].BankTransferId || !proto.Equal(&got, want[i]) {
			t.Fatalf("event %d = %s/%s %v, want bank/%s %v", i, ev.Aggregate, ev.Key, &got, want[i].BankTransferId, want[i])
		}
	}
}
