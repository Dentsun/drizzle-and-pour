//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/banksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/store"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/webhook"
)

func TestMain(m *testing.M) { os.Exit(banksimtest.Main(m)) }

const signingKey = "test-webhook-hmac-not-a-real-one"

var account = uuid.MustParse("0190a1b2-c3d4-7e5f-8a6b-000000000001")

// accounts is a fake accounts-api: it records every webhook and answers with whatever reply says for that request number.
type accounts struct {
	srv   *httptest.Server
	mu    sync.Mutex
	got   []received
	reply func(n int, body []byte) (int, string)
}

type received struct {
	body      []byte
	signature string
}

func newAccounts(t *testing.T) *accounts {
	t.Helper()
	a := &accounts{reply: func(int, []byte) (int, string) { return http.StatusOK, `{"status":"applied"}` }}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		a.got = append(a.got, received{body, r.Header.Get("X-Drizzle-Signature")})
		n := len(a.got)
		reply := a.reply
		a.mu.Unlock()
		status, out := reply(n, body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *accounts) requests() []received {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]received(nil), a.got...)
}

// env is one bank-sim over a migrated database, with a fake accounts-api and a clock that moves only when told to.
type env struct {
	db       *banksimtest.DB
	clock    *clock.Fake
	accounts *accounts
	srv      http.Handler
	sender   *webhook.Sender
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return restart(t, &env{db: banksimtest.New(t), clock: clock.NewFake(time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC)), accounts: newAccounts(t)})
}

// restart builds a new store, handler and sender on fresh pools over the same database: what a process restart leaves.
func restart(t *testing.T, e *env) *env {
	t.Helper()
	pool := e.db.AppPool(8)
	e.srv = New(store.New(pool, e.clock)).Routes()
	e.sender = webhook.New(pool, e.clock, e.accounts.srv.URL, signingKey)
	e.sender.Backoff = func(int32) time.Duration { return time.Second }
	return e
}

func (e *env) do(method, path, key, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) deliver(t *testing.T) int {
	t.Helper()
	n, err := e.sender.DeliverDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func transferBody(cents int) string {
	return fmt.Sprintf(`{"account_id":%q,"amount_minor":%d}`, account, cents)
}

func idOf(t *testing.T, body string) string {
	t.Helper()
	var v struct{ ID string }
	if err := json.Unmarshal([]byte(body), &v); err != nil || v.ID == "" {
		t.Fatalf("no id in %q: %v", body, err)
	}
	return v.ID
}

func errorOf(t *testing.T, body string) string {
	t.Helper()
	var v struct{ Error string }
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("not an error body %q: %v", body, err)
	}
	return v.Error
}

// transfer posts a transfer and returns its ID.
func (e *env) transfer(t *testing.T, key string, cents int) string {
	t.Helper()
	status, body := e.do(http.MethodPost, "/v1/transfers", key, transferBody(cents))
	if status != http.StatusCreated {
		t.Fatalf("transfer %s: %d %s", key, status, body)
	}
	return idOf(t, body)
}

func (e *env) debit(key string, cents int) (int, string) {
	return e.do(http.MethodPost, "/v1/debits", key, fmt.Sprintf(`{"amount_minor":%d}`, cents))
}

func (e *env) statement(t *testing.T, date string) (closing int64, entries []map[string]any) {
	t.Helper()
	status, body := e.do(http.MethodGet, "/v1/statements/"+date, "", "")
	if status != http.StatusOK {
		t.Fatalf("statement %s: %d %s", date, status, body)
	}
	var s struct {
		BusinessDate string           `json:"business_date"`
		Closing      int64            `json:"closing_balance_minor"`
		Entries      []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &s); err != nil || s.BusinessDate != date {
		t.Fatalf("statement %s: %q: %v", date, body, err)
	}
	return s.Closing, s.Entries
}

func TestBankSim_Transfer_SendsWebhookWithRetries(t *testing.T) {
	e := newEnv(t)
	e.accounts.reply = func(n int, _ []byte) (int, string) {
		switch n {
		case 1:
			return http.StatusServiceUnavailable, `{"reason":"ledger_unavailable"}`
		case 2:
			return http.StatusUnprocessableEntity, `{"reason":"unknown_transfer"}`
		}
		return http.StatusOK, `{"status":"applied"}`
	}
	id := e.transfer(t, "addfunds:1", 10000)

	if n := e.deliver(t); n != 1 { // attempt 1: 503
		t.Fatalf("first pass attempted %d deliveries", n)
	}
	if n := e.deliver(t); n != 0 {
		t.Fatalf("a failed delivery was retried before its back-off ended (%d)", n)
	}
	e.clock.Advance(time.Second)
	e.deliver(t) // attempt 2: 422 unknown_transfer, retried like a 5xx
	e.clock.Advance(time.Second)
	e.deliver(t) // attempt 3: 200

	got := e.accounts.requests()
	if len(got) != 3 {
		t.Fatalf("accounts-api saw %d requests, want 3", len(got))
	}
	for i, r := range got {
		if string(r.body) != string(got[0].body) {
			t.Errorf("request %d carried other bytes than request 0", i)
		}
		if r.signature != webhook.Sign(signingKey, r.body) || !strings.HasPrefix(r.signature, "sha256=") {
			t.Errorf("request %d signature %q does not match the body", i, r.signature)
		}
	}
	var sent struct {
		Type           string `json:"type"`
		BankTransferID string `json:"bank_transfer_id"`
		AccountID      string `json:"account_id"`
		AmountMinor    int64  `json:"amount_minor"`
	}
	if err := json.Unmarshal(got[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Type != "deposit" || sent.BankTransferID != id || sent.AccountID != account.String() || sent.AmountMinor != 10000 {
		t.Fatalf("webhook body: %+v", sent)
	}

	status, body := e.do(http.MethodPost, "/v1/transfers", "addfunds:1", transferBody(10000))
	if status != http.StatusOK || !strings.Contains(body, `"delivered"`) {
		t.Fatalf("after delivery a repeat answered %d %s", status, body)
	}
	e.clock.Advance(time.Hour)
	if n := e.deliver(t); n != 0 {
		t.Fatalf("a delivered webhook was sent again (%d)", n)
	}
}

func TestBankSim_Webhook_PermanentRefusalEndsDeliveryAndMarksTransferFailed(t *testing.T) {
	e := newEnv(t)
	e.accounts.reply = func(int, []byte) (int, string) { return http.StatusUnauthorized, `{"reason":"invalid_signature"}` }
	e.transfer(t, "addfunds:1", 500)
	e.deliver(t)
	e.clock.Advance(time.Hour)
	e.deliver(t)
	if n := len(e.accounts.requests()); n != 1 {
		t.Fatalf("a 401 was retried: %d requests", n)
	}
	status, body := e.do(http.MethodPost, "/v1/transfers", "addfunds:1", transferBody(500))
	if status != http.StatusOK || !strings.Contains(body, `"failed"`) {
		t.Fatalf("repeat after a refused delivery: %d %s", status, body)
	}
}

// getTransfer is one call of GET /v1/transfers/{id}: the status code and the decoded reply.
func (e *env) getTransfer(t *testing.T, id string) (int, store.TransferState) {
	t.Helper()
	status, body := e.do(http.MethodGet, "/v1/transfers/"+id, "", "")
	var out store.TransferState
	if status == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("not a transfer %q: %v", body, err)
		}
	}
	return status, out
}

func TestBankSim_GetTransfer_ReportsTheStatusAndWritesNothing(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "addfunds:1", 500)
	rows := func() [3]int {
		return [3]int{e.count(t, "transfers"), e.count(t, "webhook_deliveries"), e.count(t, "debits")}
	}
	before := rows()

	status, got := e.getTransfer(t, id)
	if status != http.StatusOK || got.ID != id || got.AccountID != account || got.AmountMinor != 500 || got.Status != "pending" {
		t.Fatalf("a new transfer read as %d %+v, want pending for the account and 500", status, got)
	}
	e.deliver(t)
	if _, got = e.getTransfer(t, id); got.Status != "delivered" {
		t.Fatalf("after the webhook was acknowledged the status is %q, want delivered", got.Status)
	}
	if after := rows(); after != before {
		t.Fatalf("reads changed the rows: %v before, %v after", before, after)
	}
}

func TestBankSim_GetTransfer_PermanentRefusalReadsAsFailed(t *testing.T) {
	e := newEnv(t)
	e.accounts.reply = func(int, []byte) (int, string) { return http.StatusUnauthorized, `{"reason":"invalid_signature"}` }
	id := e.transfer(t, "addfunds:1", 500)
	e.deliver(t)
	if _, got := e.getTransfer(t, id); got.Status != "failed" {
		t.Fatalf("a refused delivery reads as %q, want failed", got.Status)
	}
}

func TestBankSim_GetTransfer_UnknownIsNotFoundAndMakesNothing(t *testing.T) {
	e := newEnv(t)
	status, body := e.do(http.MethodGet, "/v1/transfers/bt_unknown", "", "")
	if status != http.StatusNotFound || errorOf(t, body) != "not_found" {
		t.Fatalf("unknown transfer: %d %s", status, body)
	}
	if n := e.count(t, "transfers"); n != 0 {
		t.Fatalf("a read of an unknown transfer made %d transfers", n)
	}
}

func TestBankSim_Transfer_Duplicate_OneRow(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, func() (string, error) { return e.postTransfer("addfunds:dup", 10000) })
	if n := e.count(t, "transfers"); n != 1 {
		t.Fatalf("%d transfer rows after a duplicate request", n)
	}
	if n := e.count(t, "webhook_deliveries"); n != 1 {
		t.Fatalf("%d deliveries after a duplicate request", n)
	}
	if status, body := e.do(http.MethodPost, "/v1/transfers", "addfunds:dup", transferBody(10001)); status != http.StatusConflict || errorOf(t, body) != "idempotency_conflict" {
		t.Fatalf("same key, other amount: %d %s", status, body)
	}
}

func TestBankSim_Transfer_Concurrent_OneRow(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 12, func() (string, error) { return e.postTransfer("addfunds:race", 10000) })
	if n := e.count(t, "transfers"); n != 1 {
		t.Fatalf("%d transfer rows after concurrent requests", n)
	}
	if n := e.count(t, "webhook_deliveries"); n != 1 {
		t.Fatalf("%d deliveries after concurrent requests", n)
	}
}

func TestBankSim_Transfer_InvalidRequestRefused(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct{ key, body string }{
		"no key":          {"", transferBody(100)},
		"zero amount":     {"k", transferBody(0)},
		"negative amount": {"k", transferBody(-5)},
		"no account":      {"k", `{"amount_minor":100}`},
		"unknown field":   {"k", `{"account_id":"` + account.String() + `","amount_minor":100,"note":"x"}`},
		"not json":        {"k", `nope`},
	} {
		if status, body := e.do(http.MethodPost, "/v1/transfers", c.key, c.body); status != http.StatusBadRequest || errorOf(t, body) != "invalid_request" {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	if n := e.count(t, "transfers"); n != 0 {
		t.Fatalf("%d rows written for refused requests", n)
	}
}

// postTransfer is one call of POST /v1/transfers for the idempotency helpers: 200 or 201, and the transfer ID as the result.
func (e *env) postTransfer(key string, cents int) (string, error) {
	status, body := e.do(http.MethodPost, "/v1/transfers", key, transferBody(cents))
	if status != http.StatusOK && status != http.StatusCreated {
		return "", fmt.Errorf("status %d: %s", status, body)
	}
	var v struct{ ID string }
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return "", err
	}
	return v.ID, nil
}

func (e *env) postDebit(key string, cents int) (string, error) {
	status, body := e.debit(key, cents)
	if status != http.StatusOK && status != http.StatusCreated {
		return "", fmt.Errorf("status %d: %s", status, body)
	}
	var v struct{ ID string }
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return "", err
	}
	return v.ID, nil
}

func (e *env) postReturn(transferID, returnID string) (string, error) {
	status, body := e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":%q}`, transferID, returnID))
	if status != http.StatusOK && status != http.StatusCreated {
		return "", fmt.Errorf("status %d: %s", status, body)
	}
	var v struct {
		ReturnID    string `json:"return_id"`
		AmountMinor int64  `json:"amount_minor"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d", v.ReturnID, v.AmountMinor), nil
}

func TestBankSim_Debit_Duplicate_OneDebit(t *testing.T) {
	e := newEnv(t)
	e.transfer(t, "t1", 10000)
	idempotencytest.Duplicate(t, func() (string, error) { return e.postDebit("ramp:liq:2026-12-04", 3500) })
	if n := e.count(t, "debits"); n != 1 {
		t.Fatalf("%d debit rows after a duplicate request", n)
	}
	if closing, _ := e.statement(t, "2026-12-04"); closing != 6500 {
		t.Fatalf("closing balance %d, want 6500", closing)
	}
	if status, body := e.debit("ramp:liq:2026-12-04", 3600); status != http.StatusConflict || errorOf(t, body) != "idempotency_conflict" {
		t.Fatalf("same key, other amount: %d %s", status, body)
	}
}

func TestBankSim_Debit_Concurrent_OneDebit(t *testing.T) {
	e := newEnv(t)
	e.transfer(t, "t1", 10000)
	idempotencytest.Concurrent(t, 12, func() (string, error) { return e.postDebit("ramp:liq:2026-12-04", 3500) })
	if n := e.count(t, "debits"); n != 1 {
		t.Fatalf("%d debit rows after concurrent requests", n)
	}
}

func TestBankSim_Debit_ConcurrentDifferentKeys_NeverOverdraw(t *testing.T) {
	e := newEnv(t)
	e.transfer(t, "t1", 100)
	const debits, each = 24, 10 // the balance holds exactly ten
	var wg sync.WaitGroup
	statuses := make([]int, debits)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], _ = e.debit(fmt.Sprintf("ramp:%d", i), each)
		}()
	}
	wg.Wait()
	created := 0
	for _, s := range statuses {
		if s == http.StatusCreated {
			created++
		} else if s != http.StatusUnprocessableEntity {
			t.Fatalf("unexpected status %d", s)
		}
	}
	if created != 10 || e.count(t, "debits") != 10 {
		t.Fatalf("%d debits of %d were taken from a balance of 100", created, each)
	}
}

func TestBankSim_Debit_InsufficientFunds_Refused(t *testing.T) {
	e := newEnv(t)
	e.transfer(t, "t1", 1000)
	status, body := e.debit("ramp:big", 1001)
	if status != http.StatusUnprocessableEntity || errorOf(t, body) != "insufficient_funds" {
		t.Fatalf("%d %s", status, body)
	}
	if n := e.count(t, "debits"); n != 0 {
		t.Fatalf("a refused debit left %d rows", n)
	}
	if status, _ := e.debit("ramp:exact", 1000); status != http.StatusCreated {
		t.Fatalf("a debit of the whole balance answered %d", status)
	}
	if status, body := e.do(http.MethodPost, "/v1/debits", "", `{"amount_minor":5}`); status != http.StatusBadRequest {
		t.Fatalf("a debit without a key answered %d %s", status, body)
	}
}

func TestBankSim_Return_OnlyOnce(t *testing.T) {
	e := newEnv(t)
	first, second := e.transfer(t, "t1", 10000), e.transfer(t, "t2", 2500)

	status, body := e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_1"}`, first))
	if status != http.StatusCreated || !strings.Contains(body, `"amount_minor":10000`) {
		t.Fatalf("first return: %d %s", status, body)
	}
	if status, _ := e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_1"}`, first)); status != http.StatusOK {
		t.Fatalf("repeat of a return answered %d", status)
	}
	status, body = e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_other"}`, first))
	if status != http.StatusConflict || errorOf(t, body) != "already_returned" {
		t.Fatalf("second return of one transfer: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_1"}`, second))
	if status != http.StatusConflict || errorOf(t, body) != "idempotency_conflict" {
		t.Fatalf("return_id reused for another transfer: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, "/v1/returns", "", `{"transfer_id":"bt_00000000000000000000000000000000","return_id":"ret_x"}`)
	if status != http.StatusNotFound || errorOf(t, body) != "not_found" {
		t.Fatalf("return of an unknown transfer: %d %s", status, body)
	}
	if n := e.count(t, "returns"); n != 1 {
		t.Fatalf("%d return rows", n)
	}
	if n := e.count(t, "webhook_deliveries"); n != 3 { // two transfers and one return
		t.Fatalf("%d deliveries, want 3", n)
	}
}

func TestBankSim_Return_Duplicate_OneReturn(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "t1", 10000)
	idempotencytest.Duplicate(t, func() (string, error) { return e.postReturn(id, "ret_dup") })
	if n := e.count(t, "returns"); n != 1 {
		t.Fatalf("%d return rows after a duplicate request", n)
	}
}

func TestBankSim_Return_Concurrent_OneReturn(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "t1", 10000)
	idempotencytest.Concurrent(t, 12, func() (string, error) { return e.postReturn(id, "ret_race") })
	if n := e.count(t, "returns"); n != 1 {
		t.Fatalf("%d return rows after concurrent requests", n)
	}
	if n := e.count(t, "webhook_deliveries"); n != 2 {
		t.Fatalf("%d deliveries, want 2", n)
	}
}

func TestBankSim_Return_ConcurrentOtherReturnIDs_OnlyOneWins(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "t1", 10000)
	var wg sync.WaitGroup
	statuses := make([]int, 8)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], _ = e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_%d"}`, id, i))
		}()
	}
	wg.Wait()
	created := 0
	for _, s := range statuses {
		switch s {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Fatalf("unexpected status %d", s)
		}
	}
	if created != 1 || e.count(t, "returns") != 1 {
		t.Fatalf("%d returns of one transfer were recorded", created)
	}
}

func TestBankSim_Statement_MatchesActivity(t *testing.T) {
	e := newEnv(t)
	first := e.transfer(t, "t1", 10000)
	e.clock.Advance(time.Minute)
	e.transfer(t, "t2", 5000)
	e.clock.Advance(time.Minute)
	if status, body := e.debit("ramp:liq:2026-12-04", 3500); status != http.StatusCreated {
		t.Fatalf("%d %s", status, body)
	}
	e.clock.Advance(24 * time.Hour)
	if status, body := e.do(http.MethodPost, "/v1/returns", "", fmt.Sprintf(`{"transfer_id":%q,"return_id":"ret_1"}`, first)); status != http.StatusCreated {
		t.Fatalf("%d %s", status, body)
	}

	closing, entries := e.statement(t, "2026-12-04")
	if closing != 11500 || len(entries) != 3 {
		t.Fatalf("day one: closing %d with %d entries, want 11500 with 3", closing, len(entries))
	}
	want := []struct {
		kind   string
		amount float64
	}{{"transfer", 10000}, {"transfer", 5000}, {"debit", -3500}}
	for i, w := range want {
		if entries[i]["kind"] != w.kind || entries[i]["amount_minor"] != w.amount {
			t.Errorf("entry %d: %v, want %s %v", i, entries[i], w.kind, w.amount)
		}
	}
	if entries[2]["ref"] != "ramp:liq:2026-12-04" || entries[0]["ref"] != account.String() {
		t.Errorf("entry references: %v", entries)
	}
	closing, entries = e.statement(t, "2026-12-05")
	if closing != 1500 || len(entries) != 1 || entries[0]["kind"] != "return" || entries[0]["amount_minor"] != float64(-10000) || entries[0]["ref"] != first {
		t.Fatalf("day two: closing %d, entries %v", closing, entries)
	}
	if closing, entries = e.statement(t, "2026-12-03"); closing != 0 || len(entries) != 0 {
		t.Fatalf("before any activity: closing %d, entries %v", closing, entries)
	}
	if closing, _ = e.statement(t, "2027-01-01"); closing != 1500 {
		t.Fatalf("a future date reports %d, want the balance so far (1500)", closing)
	}
	if status, _ := e.do(http.MethodGet, "/v1/statements/2026-13-45", "", ""); status != http.StatusBadRequest {
		t.Fatalf("a malformed date answered %d", status)
	}
}

func TestBankSim_Statement_ReturnCanTakeBalanceBelowZero(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "t1", 1000)
	if status, _ := e.debit("ramp:all", 1000); status != http.StatusCreated {
		t.Fatal("debit refused")
	}
	if _, err := e.postReturn(id, "ret_1"); err != nil {
		t.Fatal(err)
	}
	if closing, _ := e.statement(t, "2026-12-04"); closing != -1000 {
		t.Fatalf("closing %d, want -1000", closing)
	}
}

func TestBankSim_Faults_DuplicateWebhookSentTwice(t *testing.T) {
	e := newEnv(t)
	if status, body := e.do(http.MethodPut, "/v1/faults", "", `{"duplicate_webhook":true}`); status != http.StatusOK || !strings.Contains(body, `"duplicate_webhook":true`) {
		t.Fatalf("%d %s", status, body)
	}
	e.transfer(t, "t1", 10000)
	e.deliver(t)
	got := e.accounts.requests()
	if len(got) != 2 || string(got[0].body) != string(got[1].body) {
		t.Fatalf("accounts-api saw %d requests, want the same one twice", len(got))
	}
	if status, body := e.do(http.MethodPost, "/v1/transfers", "t1", transferBody(10000)); status != http.StatusOK || !strings.Contains(body, `"delivered"`) {
		t.Fatalf("%d %s", status, body)
	}
}

func TestBankSim_Faults_PutReplacesTheWholeSetAndValidates(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPut, "/v1/faults", "", `{"duplicate_webhook":true,"debit_failures":3,"slow_ms":10}`)
	status, body := e.do(http.MethodPut, "/v1/faults", "", `{"debit_failures":1}`)
	var set map[string]any
	if err := json.Unmarshal([]byte(body), &set); err != nil || status != http.StatusOK || fmt.Sprint(set) != "map[debit_failures:1 duplicate_webhook:false slow_ms:0]" {
		t.Fatalf("a field left out must go off: %d %s", status, body)
	}
	for _, bad := range []string{`{"slow_ms":60001}`, `{"slow_ms":-1}`, `{"debit_failures":-1}`, `{"other":1}`, `nope`} {
		if status, body := e.do(http.MethodPut, "/v1/faults", "", bad); status != http.StatusBadRequest || errorOf(t, body) != "invalid_request" {
			t.Errorf("%s: %d %s", bad, status, body)
		}
	}
}

func TestBankSim_Faults_SlowMsDelaysOtherRoutes(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPut, "/v1/faults", "", `{"slow_ms":150}`)
	start := time.Now()
	e.statement(t, "2026-12-04")
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Fatalf("a statement took %v with slow_ms 150", took)
	}
	// The fault route itself is never slowed, so it can switch the fault off; the margin is wide so a loaded machine does not flake.
	e.do(http.MethodPut, "/v1/faults", "", `{"slow_ms":3000}`)
	start = time.Now()
	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("PUT /v1/faults took %v with slow_ms 3000", took)
	}
}

// putFaults is one call of PUT /v1/faults for the idempotency helpers; the reply body is the result.
func (e *env) putFaults() (string, error) {
	status, body := e.do(http.MethodPut, "/v1/faults", "", `{"duplicate_webhook":true,"debit_failures":2}`)
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", status, body)
	}
	return body, nil
}

func (e *env) requireOneFaultsRow(t *testing.T) {
	t.Helper()
	var rows, failures int
	var dup bool
	err := e.db.Owner.QueryRow(context.Background(), "select count(*), min(debit_failures), bool_and(duplicate_webhook) from faults").Scan(&rows, &failures, &dup)
	if err != nil || rows != 1 || failures != 2 || !dup {
		t.Fatalf("faults rows %d, debit_failures %d, duplicate_webhook %v: %v", rows, failures, dup, err)
	}
}

func TestBankSim_Faults_Put_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, e.putFaults)
	e.requireOneFaultsRow(t)
}

func TestBankSim_Faults_Put_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 12, e.putFaults)
	e.requireOneFaultsRow(t)
}

func TestBankSim_Return_WebhookCarriesTheReturnAndSignsIt(t *testing.T) {
	e := newEnv(t)
	id := e.transfer(t, "t1", 10000)
	if _, err := e.postReturn(id, "ret_1"); err != nil {
		t.Fatal(err)
	}
	if n := e.deliver(t); n != 2 {
		t.Fatalf("delivered %d webhooks, want the deposit and the return", n)
	}
	got := e.accounts.requests()
	if len(got) != 2 {
		t.Fatalf("accounts-api saw %d requests", len(got))
	}
	var sent struct {
		Type        string `json:"type"`
		ReturnID    string `json:"return_id"`
		ReturnOf    string `json:"return_of"`
		AmountMinor int64  `json:"amount_minor"`
	}
	if err := json.Unmarshal(got[1].body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Type != "return" || sent.ReturnID != "ret_1" || sent.ReturnOf != id || sent.AmountMinor != 10000 {
		t.Fatalf("return webhook body: %s", got[1].body)
	}
	if got[1].signature != webhook.Sign(signingKey, got[1].body) {
		t.Fatalf("return webhook signature %q does not match its body", got[1].signature)
	}
}

func TestBankSim_Faults_DebitFailuresThenSucceed(t *testing.T) {
	e := newEnv(t)
	e.transfer(t, "t1", 10000)
	e.do(http.MethodPut, "/v1/faults", "", `{"debit_failures":2}`)
	for i := range 2 {
		status, body := e.debit("ramp:liq:2026-12-04", 3500)
		if status != http.StatusServiceUnavailable || errorOf(t, body) != "bank_unavailable" {
			t.Fatalf("debit %d: %d %s", i, status, body)
		}
		if n := e.count(t, "debits"); n != 0 {
			t.Fatalf("a failed debit left %d rows", n)
		}
	}
	if status, body := e.debit("ramp:liq:2026-12-04", 3500); status != http.StatusCreated {
		t.Fatalf("the debit after the failures: %d %s", status, body)
	}
	if n := e.count(t, "debits"); n != 1 {
		t.Fatalf("%d debit rows", n)
	}
}

func TestBankSim_Restart_KeepsStatement(t *testing.T) {
	e := newEnv(t)
	e.accounts.reply = func(int, []byte) (int, string) { return http.StatusServiceUnavailable, `{}` }
	transferID := e.transfer(t, "t1", 10000)
	debitStatus, debitBody := e.debit("ramp:liq:2026-12-04", 3500)
	if debitStatus != http.StatusCreated {
		t.Fatalf("%d %s", debitStatus, debitBody)
	}
	e.do(http.MethodPut, "/v1/faults", "", `{"debit_failures":1}`)
	e.deliver(t) // attempt 1 fails; the delivery stays pending
	closingBefore, entriesBefore := e.statement(t, "2026-12-04")

	e.accounts.reply = func(int, []byte) (int, string) { return http.StatusOK, `{"status":"applied"}` }
	restart(t, e)

	closingAfter, entriesAfter := e.statement(t, "2026-12-04")
	if closingAfter != closingBefore || closingAfter != 6500 || fmt.Sprint(entriesAfter) != fmt.Sprint(entriesBefore) {
		t.Fatalf("statement changed over a restart: %d %v, then %d %v", closingBefore, entriesBefore, closingAfter, entriesAfter)
	}
	if status, body := e.do(http.MethodPost, "/v1/transfers", "t1", transferBody(10000)); status != http.StatusOK || idOf(t, body) != transferID {
		t.Fatalf("a repeat of a transfer after a restart: %d %s", status, body)
	}
	if status, _ := e.debit("ramp:other", 100); status != http.StatusServiceUnavailable {
		t.Fatalf("the fault did not survive the restart: %d", status)
	}
	if status, again := e.debit("ramp:liq:2026-12-04", 3500); status != http.StatusOK || idOf(t, again) != idOf(t, debitBody) {
		t.Fatalf("a repeat of a debit after a restart: %d %s", status, again)
	}
	if n := e.count(t, "debits"); n != 1 {
		t.Fatalf("%d debit rows after a restart", n)
	}

	e.clock.Advance(time.Second)
	if n := e.deliver(t); n != 1 {
		t.Fatalf("the pending webhook was not picked up after the restart (%d)", n)
	}
	if status, body := e.do(http.MethodPost, "/v1/transfers", "t1", transferBody(10000)); status != http.StatusOK || !strings.Contains(body, `"delivered"`) {
		t.Fatalf("%d %s", status, body)
	}
}
