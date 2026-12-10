//go:build integration

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
)

const (
	shopID     = "SHOP30000000001"
	shopKey    = "test-merchant-key-shop-aaaaaaaaaaaaaaaa"
	shopOrigin = "http://localhost:8082"
	otherID    = "SIMGROCER000001"
	otherKey   = "test-merchant-key-grocer-bbbbbbbbbbbbbb"
	// otherOrigin is allowed for the other merchant only.
	otherOrigin = "https://grocer.example"
	sessionID   = "cs_01JEXAMPLE"
	contractFn  = "../../api/acquirer.openapi.yaml"
)

// acq is an environment with merchant keys set and a Luhn-valid test card.
type acq struct {
	*env
	card string
	// contract is the router of the acquirer contract; every reply is checked against it.
	route routers.Router
	doc   *openapi3.T
}

func newAcq(t *testing.T) *acq { return newAcqWithPool(t, 4) }

func newAcqWithPool(t *testing.T, conns int32) *acq {
	t.Helper()
	e := newEnvWithPool(t, conns)
	for id, m := range map[string]struct{ key, origin string }{shopID: {shopKey, shopOrigin}, otherID: {otherKey, otherOrigin}} {
		sum := sha256.Sum256([]byte(m.key))
		if _, err := e.db.Owner.Exec(context.Background(), "update merchants set api_key_hash = $1, allowed_origins = $2 where merchant_id = $3", sum[:], []string{m.origin}, id); err != nil {
			t.Fatal(err)
		}
	}
	card, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromFile(contractFn)
	if err != nil {
		t.Fatal(err)
	}
	doc.Servers = nil
	route, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	return &acq{env: e, card: card, route: route, doc: doc}
}

// post sends one acquirer call and fails the test when the reply does not match the contract.
func (a *acq) post(t *testing.T, path, bearer, key, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := a.serve(t, req)
	return rec.Code, rec.Body.String()
}

// serve sends one request and fails the test when the reply does not match the contract.
func (a *acq) serve(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	a.srv.ServeHTTP(rec, req)
	a.matchContract(t, req, rec)
	return rec
}

// tokenFrom sends a payment-token call as a browser on origin would ("" for a server-to-server call).
func (a *acq) tokenFrom(t *testing.T, origin, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/acquirer/payment_tokens", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return a.serve(t, req)
}

func (a *acq) matchContract(t *testing.T, req *http.Request, rec *httptest.ResponseRecorder) {
	t.Helper()
	route, params, err := a.route.FindRoute(req)
	if err != nil {
		if !strings.HasSuffix(req.URL.Path, "/nothing") { // the one path that is in no contract
			t.Errorf("%s is not in the contract: %v", req.URL.Path, err)
		}
		return
	}
	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route},
		Status:                 rec.Code,
		Header:                 rec.Header(),
		Body:                   asBody(rec.Body.Bytes()),
	}
	if err := openapi3filter.ValidateResponse(context.Background(), in); err != nil {
		t.Errorf("%s answered %d %s, which is not what the contract allows: %v", req.URL.Path, rec.Code, rec.Body.String(), err)
	}
}

type closer struct{ *bytes.Reader }

func (closer) Close() error { return nil }

func asBody(b []byte) closer { return closer{bytes.NewReader(b)} }

func (a *acq) tokenBody(merchant string, max int64) string {
	return fmt.Sprintf(`{"card":{"number":%q,"expiry":"2912"},"allowance":{"merchant_id":%q,"checkout_session_id":%q,"max_amount_minor":%d,"currency":"USD","expires_at":%q}}`,
		a.card, merchant, sessionID, max, a.clock.Now().Add(4*time.Minute).Format(time.RFC3339))
}

func authBody(token, merchant string, amount int64) string {
	return fmt.Sprintf(`{"token":%q,"merchant_id":%q,"checkout_session_id":%q,"amount_minor":%d,"currency":"USD"}`, token, merchant, sessionID, amount)
}

// newToken mints a token for the merchant and returns it.
func (a *acq) newToken(t *testing.T, merchant string, max int64) string {
	t.Helper()
	status, body := a.post(t, "/v1/acquirer/payment_tokens", "", "tok-"+fmt.Sprint(a.count(t, "payment_tokens")), a.tokenBody(merchant, max))
	if status != http.StatusCreated {
		t.Fatalf("payment token: %d %s", status, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

func field(t *testing.T, body, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return fmt.Sprint(m[name])
}

func TestPaymentToken_CreatesAHashedOneTimeToken(t *testing.T) {
	a := newAcq(t)
	status, body := a.post(t, "/v1/acquirer/payment_tokens", "", "k1", a.tokenBody(shopID, 3500))
	if status != http.StatusCreated {
		t.Fatalf("%d %s, want 201", status, body)
	}
	token := field(t, body, "token")
	var stored int
	if err := a.db.Owner.QueryRow(context.Background(),
		"select count(*) from payment_tokens where token_hash = $1 and merchant_id = $2 and pan = $3", sha256Of(token), shopID, a.card).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("%d token rows with the token's hash (%v), want 1", stored, err)
	}
	var plain int
	if err := a.db.Owner.QueryRow(context.Background(), "select count(*) from payment_tokens where token_hash = $1", []byte(token)).Scan(&plain); err != nil || plain != 0 {
		t.Errorf("the token is stored in the clear")
	}
}

func sha256Of(s string) []byte { sum := sha256.Sum256([]byte(s)); return sum[:] }

// The browser call from the merchant's own page: every reply, the replayed one too, names the origin.
func TestPaymentToken_Duplicate(t *testing.T) {
	a := newAcq(t)
	idempotencytest.Duplicate(t, func() (string, error) {
		rec := a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500))
		if rec.Code != http.StatusCreated || rec.Header().Get("Access-Control-Allow-Origin") != shopOrigin {
			return "", fmt.Errorf("status %d, allow-origin %q: %s", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"), rec.Body.String())
		}
		return rec.Body.String(), nil
	})
	if n := a.count(t, "payment_tokens"); n != 1 {
		t.Errorf("%d tokens for one key, want 1", n)
	}
}

func TestPaymentToken_Concurrent(t *testing.T) {
	a := newAcq(t)
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		rec := a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500))
		if rec.Code != http.StatusCreated || rec.Header().Get("Access-Control-Allow-Origin") != shopOrigin {
			return "", fmt.Errorf("status %d, allow-origin %q: %s", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"), rec.Body.String())
		}
		return rec.Body.String(), nil
	})
	if n := a.count(t, "payment_tokens"); n != 1 {
		t.Errorf("%d tokens for one key under 8 concurrent calls, want 1", n)
	}
}

func TestPaymentToken_Refusals(t *testing.T) {
	a := newAcq(t)
	exp := func(d time.Duration) string { return a.clock.Now().Add(d).Format(time.RFC3339) }
	body := func(mutate func(string) string) string { return mutate(a.tokenBody(shopID, 3500)) }
	tests := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"not JSON", `nope`, 400, "invalid_request"},
		{"unknown field", body(func(s string) string { return strings.Replace(s, `"card"`, `"extra":1,"card"`, 1) }), 400, "invalid_request"},
		{"amount zero", a.tokenBody(shopID, 0), 400, "invalid_request"},
		{"amount over DE4", a.tokenBody(shopID, 1_000_000_000_000), 400, "invalid_request"},
		{"expiry not in the future", body(func(s string) string { return strings.Replace(s, exp(4*time.Minute), exp(-time.Second), 1) }), 400, "invalid_request"},
		{"expiry over five minutes", body(func(s string) string {
			return strings.Replace(s, exp(4*time.Minute), exp(5*time.Minute+time.Second), 1)
		}), 400, "invalid_request"},
		{"currency not a code", body(func(s string) string { return strings.Replace(s, `"USD"`, `"usd"`, 1) }), 400, "invalid_request"},
		{"unknown currency", body(func(s string) string { return strings.Replace(s, `"USD"`, `"XYZ"`, 1) }), 400, "invalid_request"},
		{"merchant not padded", a.tokenBody("shop ", 3500), 400, "invalid_request"},
		{"unknown merchant", a.tokenBody("NOSUCHMERCHANT", 3500), 422, "unknown_merchant"},
		{"card fails the check digit", strings.Replace(a.tokenBody(shopID, 3500), a.card, swapLast(a.card), 1), 422, "invalid_card"},
	}
	for _, tt := range tests {
		status, got := a.post(t, "/v1/acquirer/payment_tokens", "", "k-"+strings.ReplaceAll(tt.name, " ", "-"), tt.body)
		if status != tt.status || !strings.Contains(got, `"error":"`+tt.code+`"`) {
			t.Errorf("%s: %d %s, want %d %s", tt.name, status, got, tt.status, tt.code)
		}
		if strings.Contains(got, a.card) {
			t.Errorf("%s: the reply repeats the card number", tt.name)
		}
	}
	if n := a.count(t, "payment_tokens") + a.count(t, "idempotency_replies"); n != 0 {
		t.Errorf("%d rows left after refusals, want none: a refusal stores nothing", n)
	}
}

// swapLast changes the last digit, which breaks the Luhn check.
func swapLast(s string) string {
	last := s[len(s)-1]
	if last == '9' {
		return s[:len(s)-1] + "0"
	}
	return s[:len(s)-1] + string(last+1)
}

func TestPaymentToken_ExpiredReplyIsDeletedWithItsKey(t *testing.T) {
	a := newAcq(t)
	a.post(t, "/v1/acquirer/payment_tokens", "", "k1", a.tokenBody(shopID, 3500))
	if n := a.count(t, "idempotency_replies"); n != 1 {
		t.Fatalf("%d stored replies, want 1", n)
	}
	a.clock.Advance(3 * time.Minute)
	if err := a.handler.Sweep(context.Background()); err != nil || a.count(t, "idempotency_replies") != 1 {
		t.Fatalf("before the token expires the reply must stay (err %v)", err)
	}
	a.clock.Advance(2 * time.Minute)
	if err := a.handler.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := a.count(t, "idempotency_replies"); n != 0 {
		t.Errorf("%d stored replies after the token expired, want 0: the reply holds the token", n)
	}
}

func TestAcquirer_Authorize_Approved(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
	if status != http.StatusOK || field(t, body, "approved") != "true" || field(t, body, "response_code") != "00" ||
		field(t, body, "approval_code") != "APPR01" || len(field(t, body, "lifecycle_id")) != 15 {
		t.Fatalf("%d %s, want 200 approved with a lifecycle ID", status, body)
	}
	if got := a.sent("0100"); got != 1 {
		t.Errorf("%d 0100 messages, want 1", got)
	}
	msgs := a.issuer.Messages()
	if id, _ := msgs[0].GetString(42); id != shopID {
		t.Errorf("DE42 = %q, want the merchant's own record %q", id, shopID)
	}
	if mcc, _ := msgs[0].GetString(18); mcc != "5651" {
		t.Errorf("DE18 = %q, want the merchant record's 5651", mcc)
	}
	if pan, _ := msgs[0].GetString(2); pan != a.card {
		t.Error("the 0100 does not carry the card the token was made for")
	}
}

func TestAcquirer_Authorize_DeclineIsA200(t *testing.T) {
	a := newAcq(t)
	a.issuer.Handle = networksimtest.Decline("51")
	token := a.newToken(t, shopID, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
	if status != http.StatusOK || field(t, body, "approved") != "false" || field(t, body, "response_code") != "51" || strings.Contains(body, "approval_code") {
		t.Errorf("%d %s, want 200 approved false 51 without an approval code", status, body)
	}
}

func TestToken_ReuseRefused_NoCardMessage(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	if status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500)); status != http.StatusOK {
		t.Fatalf("first use: %d %s", status, body)
	}
	before := a.issuer.Received()
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a2", authBody(token, shopID, 3500))
	if status != http.StatusUnprocessableEntity || field(t, body, "error") != "token_rejected" {
		t.Errorf("reuse under a new key: %d %s, want 422 token_rejected", status, body)
	}
	if after := a.issuer.Received(); len(after) != len(before) {
		t.Errorf("a refused token sent card messages: %v after %v", after, before)
	}
	if n := a.count(t, "authorizations"); n != 1 {
		t.Errorf("%d authorizations, want the first only", n)
	}
	if status, again := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500)); status != http.StatusOK || field(t, again, "approved") != "true" {
		t.Errorf("the first key must still replay its own reply: %d %s", status, again)
	}
}

func TestToken_WrongMerchantRefused(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", otherKey, "a1", authBody(token, otherID, 3500))
	if status != http.StatusUnprocessableEntity || field(t, body, "error") != "token_rejected" || a.sent("0100") != 0 {
		t.Errorf("%d %s with %d 0100 messages, want 422 token_rejected and none sent", status, body, a.sent("0100"))
	}
	if status, _ := a.post(t, "/v1/acquirer/authorizations", shopKey, "a2", authBody(token, shopID, 3500)); status != http.StatusOK {
		t.Errorf("the refusal must not spend the token: owner's use got %d", status)
	}
}

func TestToken_OverMaximumRefused(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3501))
	if status != http.StatusUnprocessableEntity || field(t, body, "error") != "token_rejected" || a.sent("0100") != 0 {
		t.Errorf("%d %s with %d messages, want 422 token_rejected and none sent", status, body, a.sent("0100"))
	}
	if status, _ := a.post(t, "/v1/acquirer/authorizations", shopKey, "a2", authBody(token, shopID, 3500)); status != http.StatusOK {
		t.Errorf("the refusal must not spend the token: a valid amount got %d", status)
	}
}

func TestToken_WrongSessionCurrencyOrExpiredRefused(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	for name, body := range map[string]string{
		"another session":  strings.Replace(authBody(token, shopID, 3500), sessionID, "cs_other", 1),
		"another currency": strings.Replace(authBody(token, shopID, 3500), `"USD"`, `"EUR"`, 1),
		"unknown token":    authBody(strings.Repeat("x", 40), shopID, 3500),
	} {
		status, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "k-"+strings.ReplaceAll(name, " ", "-"), body)
		if status != http.StatusUnprocessableEntity || field(t, got, "error") != "token_rejected" {
			t.Errorf("%s: %d %s, want 422 token_rejected", name, status, got)
		}
	}
	a.clock.Advance(5 * time.Minute)
	status, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "k-expired", authBody(token, shopID, 3500))
	if status != http.StatusUnprocessableEntity || field(t, got, "error") != "token_rejected" {
		t.Errorf("expired: %d %s, want 422 token_rejected", status, got)
	}
	if a.sent("0100") != 0 {
		t.Error("a refused token reached the issuer")
	}
}

func TestAcquirer_Authorize_Duplicate(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	idempotencytest.Duplicate(t, func() (string, error) {
		status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, body)
		}
		return body, nil
	})
	if n, rows := a.sent("0100"), a.count(t, "authorizations"); n != 1 || rows != 1 {
		t.Errorf("%d 0100 messages and %d authorizations for one key, want 1 each", n, rows)
	}
}

func TestAcquirer_Authorize_Concurrent(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, body)
		}
		return body, nil
	})
	if n, rows := a.sent("0100"), a.count(t, "authorizations"); n != 1 || rows != 1 {
		t.Errorf("%d 0100 messages and %d authorizations under 8 concurrent calls, want 1 each", n, rows)
	}
}

// Two different keys race for one token: exactly one is approved and one card message goes out.
func TestAcquirer_Authorize_TwoKeysOneToken_OneWins(t *testing.T) {
	oneTokenRace(t, newAcq(t))
}

// The same race on two connections. A refused spend reads its reason while it holds a connection, so the racers can
// hold every connection and wait for one another; the race must still end.
func TestAcquirer_Authorize_TwoKeysOneToken_OneWinsOnTwoConnections(t *testing.T) {
	oneTokenRace(t, newAcqWithPool(t, 2))
}

func oneTokenRace(t *testing.T, a *acq) {
	t.Helper()
	token := a.newToken(t, shopID, 3500)
	const racers = 6
	var won, lost atomic.Int32
	done := make(chan struct{}, racers)
	for i := range racers {
		go func() {
			defer func() { done <- struct{}{} }()
			status, _ := a.post(t, "/v1/acquirer/authorizations", shopKey, fmt.Sprintf("race-%d", i), authBody(token, shopID, 3500))
			switch status {
			case http.StatusOK:
				won.Add(1)
			case http.StatusUnprocessableEntity:
				lost.Add(1)
			}
		}()
	}
	returned := 0
	timeout := time.After(30 * time.Second)
	for returned < racers {
		select {
		case <-done:
			returned++
		case <-timeout:
			// The stuck racers cannot be woken from here; done is buffered, so they return harmlessly if they ever do.
			t.Fatalf("%d of %d racers still waiting after 30s: the pool deadlocked", racers-returned, racers)
		}
	}
	if won.Load() != 1 || lost.Load() != racers-1 || a.sent("0100") != 1 {
		t.Errorf("%d approved, %d refused, %d 0100 messages; want 1, %d and 1", won.Load(), lost.Load(), a.sent("0100"), racers-1)
	}
}

func TestAcquirer_Authorize_TimeoutIsStoredAs91(t *testing.T) {
	a := newAcq(t)
	a.issuer.Handle = nil // no 0110, and no 0410 either
	token := a.newToken(t, shopID, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
	if status != http.StatusOK || field(t, body, "approved") != "false" || field(t, body, "response_code") != "91" || len(field(t, body, "lifecycle_id")) != 15 {
		t.Fatalf("%d %s, want 200 approved false 91 with a lifecycle ID", status, body)
	}
	sent := a.sent("0100")
	again, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
	if again != http.StatusOK || got != body || a.sent("0100") != sent {
		t.Errorf("repeat: %d %s, %d 0100 messages after %d; want the stored 91 and no new message", again, got, a.sent("0100"), sent)
	}
}

func TestAcquirer_Authorize_Refusals(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	good := authBody(token, shopID, 3500)
	tests := []struct {
		name, bearer, key, body string
		status                  int
		code                    string
	}{
		{"no api key", "", "k", good, 401, "unauthorized"},
		{"unknown api key", "not-a-merchant-key-at-all-0000000000", "k", good, 401, "unauthorized"},
		{"no idempotency key", shopKey, "", good, 400, "invalid_request"},
		{"bad body", shopKey, "k", `{"token":`, 400, "invalid_request"},
		{"amount zero", shopKey, "k", authBody(token, shopID, 0), 400, "invalid_request"},
		{"amount over DE4", shopKey, "k", authBody(token, shopID, 1_000_000_000_000), 400, "invalid_request"},
		{"short token", shopKey, "k", authBody("short", shopID, 3500), 400, "invalid_request"},
		{"merchant of another key", shopKey, "k", authBody(token, otherID, 3500), 403, "merchant_mismatch"},
	}
	for _, tt := range tests {
		status, got := a.post(t, "/v1/acquirer/authorizations", tt.bearer, tt.key, tt.body)
		if status != tt.status || field(t, got, "error") != tt.code {
			t.Errorf("%s: %d %s, want %d %s", tt.name, status, got, tt.status, tt.code)
		}
	}
	if n := a.count(t, "idempotency_replies"); n != 1 { // the token's own
		t.Errorf("%d stored replies, want only the token's: a 400, 401 or 403 never touches the key", n)
	}
	if a.sent("0100") != 0 {
		t.Error("a refused request reached the issuer")
	}
}

func TestAcquirer_SameKeyOtherBody_409OnlyAgainstAStoredReply(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3500))
	status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3000))
	if status != http.StatusConflict || field(t, body, "error") != "idempotency_conflict" || a.sent("0100") != 1 {
		t.Errorf("%d %s, %d messages; want 409 idempotency_conflict and no new message", status, body, a.sent("0100"))
	}
	reordered := fmt.Sprintf(`{ "currency":"USD", "amount_minor":3500, "checkout_session_id":%q, "merchant_id":%q, "token":%q }`, sessionID, shopID, token)
	if status, _ := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", reordered); status != http.StatusOK {
		t.Errorf("the same fields in another order: %d, want the stored reply", status)
	}
}

// While the first request is at the issuer, a request with the same key and another body waits: the contract allows
// 409 only against a stored reply.
func TestAcquirer_SameKeyOtherBody_WaitsForTheClaimInFlight(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	approve := a.issuer.Handle
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.issuer.Handle = func(req *moov.Message) *moov.Message {
		once.Do(func() { close(entered) })
		<-release
		return approve(req)
	}
	type result struct {
		status int
		body   string
	}
	call := func(amount int64) chan result {
		out := make(chan result, 1)
		go func() {
			status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, amount))
			out <- result{status, body}
		}()
		return out
	}
	first := call(3500)
	<-entered
	second := call(3000)
	select {
	case r := <-second:
		t.Fatalf("the other body answered %d %s while the first request was in flight, want it to wait", r.status, r.body)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if r := <-first; r.status != http.StatusOK {
		t.Errorf("first request: %d %s, want 200", r.status, r.body)
	}
	if r := <-second; r.status != http.StatusConflict || field(t, r.body, "error") != "idempotency_conflict" {
		t.Errorf("other body: %d %s, want 409 idempotency_conflict once the first reply is stored", r.status, r.body)
	}
	if n := a.sent("0100"); n != 1 {
		t.Errorf("%d 0100 messages, want 1", n)
	}
}

// A claim still running is not an expired reply, however short its token's life.
func TestSweep_KeepsAClaimStillInFlight(t *testing.T) {
	a := newAcq(t)
	now := a.clock.Now()
	for key, status := range map[string]any{"running": nil, "stored": 200} {
		if _, err := a.db.Owner.Exec(context.Background(),
			"insert into idempotency_replies (scope, key, fingerprint, status_code, claimed_at, expires_at) values ('s', $1, decode('00', 'hex'), $2, $3, $3)", key, status, now); err != nil {
			t.Fatal(err)
		}
	}
	a.clock.Advance(time.Second)
	if err := a.handler.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	var keys []string
	rows, err := a.db.Owner.Query(context.Background(), "select key from idempotency_replies")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 1 || keys[0] != "running" {
		t.Errorf("rows left = %v, want only the claim in flight", keys)
	}
}

// A database failure is not the merchant's mistake: it is a retryable 503, not 422 unknown_merchant.
func TestPaymentToken_DatabaseFailureIs503(t *testing.T) {
	a := newAcq(t)
	if _, err := a.db.Owner.Exec(context.Background(), "revoke select on merchants from network_sim_app"); err != nil {
		t.Fatal(err)
	}
	status, body := a.post(t, "/v1/acquirer/payment_tokens", "", "k1", a.tokenBody(shopID, 3500))
	if status != http.StatusServiceUnavailable || field(t, body, "error") != "acquirer_unavailable" {
		t.Errorf("%d %s, want 503 acquirer_unavailable", status, body)
	}
}

// A key belongs to one merchant and one operation: the same string elsewhere is a different key.
func TestAcquirer_KeyBelongsToOneMerchantAndOperation(t *testing.T) {
	a := newAcq(t)
	t1 := a.newToken(t, shopID, 3500)
	t2 := a.newToken(t, otherID, 3500)
	if status, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "same", authBody(t1, shopID, 3500)); status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/authorizations", otherKey, "same", authBody(t2, otherID, 3500)); status != http.StatusOK {
		t.Errorf("another merchant, the same key: %d %s, want its own fresh authorization", status, body)
	}
	if a.sent("0100") != 2 {
		t.Errorf("%d 0100 messages, want 2", a.sent("0100"))
	}
	if status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "same", `{"lifecycle_id":"`+lastLifecycle(t, a, shopID)+`"}`); status != http.StatusOK {
		t.Errorf("another operation, the same key: %d %s, want a reversal, not a replay", status, body)
	}
}

func lastLifecycle(t *testing.T, a *acq, merchant string) string {
	t.Helper()
	var id string
	if err := a.db.Owner.QueryRow(context.Background(), "select lifecycle_id from authorizations where merchant_id = $1 order by lifecycle_id desc limit 1", merchant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (a *acq) authorizeOnce(t *testing.T, merchant, key string) string {
	t.Helper()
	token := a.newToken(t, merchant, 3500)
	status, body := a.post(t, "/v1/acquirer/authorizations", key, "auth-"+token[:8], authBody(token, merchant, 3500))
	if status != http.StatusOK {
		t.Fatalf("authorize: %d %s", status, body)
	}
	return field(t, body, "lifecycle_id")
}

func TestAcquirer_Reverse(t *testing.T) {
	a := newAcq(t)
	id := a.authorizeOnce(t, shopID, shopKey)
	status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`)
	if status != http.StatusOK || field(t, body, "response_code") != "00" || a.sent("0400") != 1 {
		t.Errorf("%d %s, %d 0400 messages; want 200 00 and one message", status, body, a.sent("0400"))
	}
	// Another key reverses again: always accepted.
	if status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r2", `{"lifecycle_id":"`+id+`"}`); status != http.StatusOK || field(t, body, "response_code") != "00" {
		t.Errorf("a second reversal: %d %s, want 200 00", status, body)
	}
}

func TestAcquirer_Reverse_Duplicate(t *testing.T) {
	a := newAcq(t)
	id := a.authorizeOnce(t, shopID, shopKey)
	idempotencytest.Duplicate(t, func() (string, error) {
		status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`)
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, body)
		}
		return body, nil
	})
	if n := a.sent("0400"); n != 1 {
		t.Errorf("%d 0400 messages for one key, want 1", n)
	}
}

func TestAcquirer_Reverse_Concurrent(t *testing.T) {
	a := newAcq(t)
	id := a.authorizeOnce(t, shopID, shopKey)
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`)
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, body)
		}
		return body, nil
	})
	if n := a.sent("0400"); n != 1 {
		t.Errorf("%d 0400 messages under 8 concurrent calls, want 1", n)
	}
}

func TestAcquirer_Reverse_OfADeclinedAuthorizationSucceeds(t *testing.T) {
	a := newAcq(t)
	a.issuer.Handle = networksimtest.Decline("51")
	id := a.authorizeOnce(t, shopID, shopKey)
	if status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`); status != http.StatusOK || field(t, body, "response_code") != "00" {
		t.Errorf("%d %s, want 200 00: nothing is held, so there is nothing to refuse", status, body)
	}
}

func TestAcquirer_Reverse_Refusals(t *testing.T) {
	a := newAcq(t)
	id := a.authorizeOnce(t, shopID, shopKey)
	tests := []struct {
		name, bearer, body string
		status             int
		code               string
	}{
		{"no api key", "", `{"lifecycle_id":"` + id + `"}`, 401, "unauthorized"},
		{"bad lifecycle id", shopKey, `{"lifecycle_id":"12"}`, 400, "invalid_request"},
		{"unknown lifecycle", shopKey, `{"lifecycle_id":"999999999999999"}`, 404, "not_found"},
		{"another merchant's lifecycle", otherKey, `{"lifecycle_id":"` + id + `"}`, 404, "not_found"},
	}
	for _, tt := range tests {
		status, got := a.post(t, "/v1/acquirer/reversals", tt.bearer, "k-"+strings.ReplaceAll(tt.name, " ", "-"), tt.body)
		if status != tt.status || field(t, got, "error") != tt.code {
			t.Errorf("%s: %d %s, want %d %s", tt.name, status, got, tt.status, tt.code)
		}
	}
	if a.sent("0400") != 0 {
		t.Error("a refused reversal reached the issuer")
	}
}

// No 0410: the reply is a 503 that is not stored, and the same key sends the 0400 again.
func TestAcquirer_Reverse_NoAnswerIs503AndNotStored(t *testing.T) {
	a := newAcq(t)
	id := a.authorizeOnce(t, shopID, shopKey)
	a.issuer.Handle = nil
	status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`)
	if status != http.StatusServiceUnavailable || field(t, body, "error") != "acquirer_unavailable" {
		t.Fatalf("%d %s, want 503 acquirer_unavailable", status, body)
	}
	first := a.sent("0400")
	if n := a.count(t, "idempotency_replies"); n != 2 { // the token's and the authorization's
		t.Errorf("%d stored replies, want the token's and the authorization's only: a 503 is never stored", n)
	}
	a.post(t, "/v1/acquirer/reversals", shopKey, "r1", `{"lifecycle_id":"`+id+`"}`)
	if a.sent("0400") <= first {
		t.Error("a repeat with the same key must send the 0400 again")
	}
}

func TestAcquirer_TraceparentIsAccepted(t *testing.T) {
	a := newAcq(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/acquirer/payment_tokens", strings.NewReader(a.tokenBody(shopID, 3500)))
	req.Header.Set("Idempotency-Key", "k1")
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	a.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Errorf("%d %s, want 201", rec.Code, rec.Body.String())
	}
}

// A takeover runs the retry's request, so the claim must carry the retry's body and the retry's token expiry: the stored
// reply holds that token, and the old body's fingerprint would replay it for a request it does not answer.
func TestPaymentToken_TakeOver_AdoptsTheRetrysBodyAndExpiry(t *testing.T) {
	a := newAcq(t)
	const scope = "acquirer:" + shopID + ":payment_tokens"
	now := a.clock.Now()
	stale, err := fingerprint([]byte(a.tokenBody(shopID, 1000)))
	if err != nil {
		t.Fatal(err)
	}
	a.handler.staleAfter = time.Minute
	if _, err := a.db.Owner.Exec(context.Background(),
		"insert into idempotency_replies (scope, key, fingerprint, claimed_at, expires_at) values ($1, 'k1', $2, $3, $4)",
		scope, stale, now.Add(-2*time.Minute), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if status, body := a.post(t, "/v1/acquirer/payment_tokens", "", "k1", a.tokenBody(shopID, 2000)); status != http.StatusCreated {
		t.Fatalf("takeover with another body: %d %s, want 201", status, body)
	}
	var expires time.Time
	if err := a.db.Owner.QueryRow(context.Background(), "select expires_at from idempotency_replies where scope = $1 and key = 'k1'", scope).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(4 * time.Minute); !expires.Equal(want) {
		t.Errorf("stored reply expires at %v, want the retry's token expiry %v", expires, want)
	}
	if status, body := a.post(t, "/v1/acquirer/payment_tokens", "", "k1", a.tokenBody(shopID, 1000)); status != http.StatusConflict || !strings.Contains(body, "idempotency_conflict") {
		t.Errorf("the abandoned body again: %d %s, want 409 idempotency_conflict", status, body)
	}
}

// crashBeforeTheReply puts the database back to what a crash after the token spend leaves: the claim on key holds no
// reply, and the clock moves past the stale window so the next call under key takes the claim over. status is the
// state the authorization was in when the process died: sent (before the 0110 was recorded), answered or timed_out.
func (a *acq) crashBeforeTheReply(t *testing.T, key, status string) {
	t.Helper()
	ctx := context.Background()
	if status == "sent" {
		if _, err := a.db.Owner.Exec(ctx, "update authorizations set status = 'sent', response_code = null, approval_code = null"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.Owner.Exec(ctx, "update idempotency_replies set status_code = null, body = null where scope = $1 and key = $2",
		"acquirer:"+shopID+":authorizations", key); err != nil {
		t.Fatal(err)
	}
	a.clock.Advance(defaultStaleAfter + time.Minute)
}

func (a *acq) packed0100s(t *testing.T) [][]byte {
	t.Helper()
	var out [][]byte
	for _, m := range a.issuer.Messages() {
		if mti, _ := m.GetMTI(); mti == "0100" {
			raw, err := m.Pack()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, raw)
		}
	}
	return out
}

// The 0110 is lost with the process that sent the 0100. The retry under the same key sends the stored 0100 again, the
// same message byte for byte (card-auth dedupes it by STAN), and answers what the issuer says.
func TestAuthorizeToken_RetryAfterALostSend_ResendsTheStoredRequest(t *testing.T) {
	a := newAcq(t)
	token := a.newToken(t, shopID, 3500)
	body := authBody(token, shopID, 3500)
	_, first := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
	a.crashBeforeTheReply(t, "a1", "sent")

	// The same key with another body is another call: it may not resume the spend.
	if status, other := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", authBody(token, shopID, 3400)); status != http.StatusUnprocessableEntity ||
		field(t, other, "error") != "token_rejected" || a.sent("0100") != 1 {
		t.Fatalf("another body under the key: %d %s with %d 0100 messages, want 422 token_rejected and none sent", status, other, a.sent("0100"))
	}
	status, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
	if status != http.StatusOK || got != first {
		t.Fatalf("retry: %d %s, want the first call's 200 %s", status, got, first)
	}
	sent := a.packed0100s(t)
	if len(sent) != 2 || !bytes.Equal(sent[0], sent[1]) {
		t.Fatalf("%d 0100 messages, want the first and one identical resend", len(sent))
	}
	var stored []byte
	if err := a.db.Owner.QueryRow(context.Background(), "select request from authorizations").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, sent[1]) {
		t.Error("the resend is not the 0100 stored with the spend")
	}
}

// INV-5: whatever state the crash left, a retry answers the one authorization the spend made and never spends the token
// again; a reply recorded before the crash is answered from the row without a new card message.
func TestAuthorizeToken_RetryNeverSpendsTheTokenTwice(t *testing.T) {
	for _, tc := range []struct {
		state, code string
		sends       int
		issuer      func(*acq)
	}{
		{state: "sent", code: "00", sends: 1, issuer: func(*acq) {}},
		{state: "answered", code: "00", issuer: func(*acq) {}},
		{state: "answered", code: "51", issuer: func(a *acq) { a.issuer.Handle = networksimtest.Decline("51") }},
		{state: "timed_out", code: "91", issuer: func(a *acq) { a.issuer.Handle = nil }},
	} {
		t.Run(tc.state+"-"+tc.code, func(t *testing.T) {
			a := newAcq(t)
			tc.issuer(a)
			body := authBody(a.newToken(t, shopID, 3500), shopID, 3500)
			_, first := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
			before := a.sent("0100")
			a.crashBeforeTheReply(t, "a1", tc.state)

			status, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
			if status != http.StatusOK || got != first || field(t, got, "response_code") != tc.code {
				t.Fatalf("retry: %d %s, want the first call's 200 %s", status, got, first)
			}
			if n := a.sent("0100") - before; n != tc.sends {
				t.Errorf("the retry sent %d 0100 messages, want %d", n, tc.sends)
			}
			if again, replay := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body); again != http.StatusOK || replay != first {
				t.Errorf("a second retry: %d %s, want the stored reply", again, replay)
			}
			if status, other := a.post(t, "/v1/acquirer/authorizations", shopKey, "a2", body); status != http.StatusUnprocessableEntity || field(t, other, "error") != "token_rejected" {
				t.Errorf("the token under another key: %d %s, want 422 token_rejected", status, other)
			}
			if n := a.count(t, "authorizations"); n != 1 {
				t.Errorf("%d authorizations, want the one the spend made", n)
			}
		})
	}
}

// Concurrent retries after the crash take the claim once: one resend, one authorization, one reply for all.
func TestAuthorizeToken_Concurrent_OneSpend(t *testing.T) {
	a := newAcq(t)
	body := authBody(a.newToken(t, shopID, 3500), shopID, 3500)
	a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
	a.crashBeforeTheReply(t, "a1", "sent")
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		status, got := a.post(t, "/v1/acquirer/authorizations", shopKey, "a1", body)
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, got)
		}
		return got, nil
	})
	if n, rows := a.sent("0100"), a.count(t, "authorizations"); n != 2 || rows != 1 {
		t.Errorf("%d 0100 messages and %d authorizations, want the first send plus one resend, and 1", n, rows)
	}
}

// getPayouts lists payouts as the merchant of bearer ("" sends no key) and checks the reply against the contract.
func (a *acq) getPayouts(t *testing.T, bearer, query string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/acquirer/payouts"+query, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := a.serve(t, req)
	return rec.Code, rec.Body.String()
}

type payoutReply struct {
	BusinessDate        string   `json:"business_date"`
	Status              string   `json:"status"`
	PayoutMinor         int64    `json:"payout_minor"`
	PayoutAddress       string   `json:"payout_address"`
	TxHash              string   `json:"tx_hash"`
	CaptureLifecycleIDs []string `json:"capture_lifecycle_ids"`
	RefundLifecycleIDs  []string `json:"refund_lifecycle_ids"`
}

func (a *acq) payouts(t *testing.T, bearer, query string) []payoutReply {
	t.Helper()
	status, body := a.getPayouts(t, bearer, query)
	if status != http.StatusOK {
		t.Fatalf("payouts %s: %d %s", query, status, body)
	}
	var out struct {
		Payouts []payoutReply `json:"payouts"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Payouts
}

var payoutNonce atomic.Int64

// storePayout stores a payout as the payer would; with a hash it gets the shop's address and the next nonce.
func (a *acq) storePayout(t *testing.T, merchant, date, status string, captures, refunds, interchange int64, hash string) {
	t.Helper()
	fee := captures / 200
	var address, txHash *string
	var nonce, block *int64
	var raw []byte
	if hash != "" {
		addr, n := "0x90F79bf6EB2c4f870365E785982E1f101E93b906", payoutNonce.Add(1)
		address, txHash, nonce, raw = &addr, &hash, &n, []byte{1}
		if status == "confirmed" || status == "reverted" {
			b := int64(7)
			block = &b
		}
	}
	if _, err := a.db.Owner.Exec(context.Background(), `insert into payouts (merchant_id, business_date, currency, captures_minor,
		refunds_minor, interchange_minor, fee_minor, payout_minor, status, payout_address, nonce, tx_hash, raw_tx, block_number, created_at, updated_at)
		values ($1, $2::date, 'USD', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, now(), now())`,
		merchant, date, captures, refunds, interchange, fee, captures-refunds-interchange-fee, status, address, nonce, txHash, raw, block); err != nil {
		t.Fatal(err)
	}
}

const (
	hashShop   = "0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060"
	hashGrocer = "0x1111111111111111111111111111111111111111111111111111111111111111"
)

func TestAcquirerPayouts_ListsOnlyTheKeysMerchant(t *testing.T) {
	a := newAcq(t)
	networksimtest.SettleDay(t, a.db, "2026-12-05",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612050000042", Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180},
		networksimtest.Record{Merchant: otherID, LifecycleID: "202612050000043", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63})
	a.storePayout(t, shopID, "2026-12-05", "confirmed", 10000, 0, 180, hashShop)
	a.storePayout(t, otherID, "2026-12-05", "confirmed", 5000, 0, 63, hashGrocer)

	shop := a.payouts(t, shopKey, "?from=2026-12-01&to=2026-12-07")
	if len(shop) != 1 || shop[0].PayoutMinor != 9770 || shop[0].TxHash != hashShop || !slices.Equal(shop[0].CaptureLifecycleIDs, []string{"202612050000042"}) {
		t.Fatalf("the shop sees %+v, want only its own 9770 payout", shop)
	}
	other := a.payouts(t, otherKey, "?from=2026-12-01&to=2026-12-07")
	if len(other) != 1 || other[0].PayoutMinor != 4912 || other[0].TxHash != hashGrocer || !slices.Equal(other[0].CaptureLifecycleIDs, []string{"202612050000043"}) {
		t.Fatalf("the grocer sees %+v, want only its own 4912 payout", other)
	}
}

func TestAcquirerPayouts_NoKeyIs401(t *testing.T) {
	a := newAcq(t)
	for _, bearer := range []string{"", "not-a-merchant-key-at-all-xxxxxxxx"} {
		for _, query := range []string{"?from=2026-12-01&to=2026-12-07", ""} {
			if status, body := a.getPayouts(t, bearer, query); status != http.StatusUnauthorized || !strings.Contains(body, `"unauthorized"`) {
				t.Errorf("key %q, query %q: %d %s, want 401 unauthorized", bearer, query, status, body)
			}
		}
	}
}

func TestAcquirerPayouts_BadRangeIs400(t *testing.T) {
	a := newAcq(t)
	for _, query := range []string{
		"", "?from=2026-12-01", "?to=2026-12-07", "?from=2026-12-1&to=2026-12-07", "?from=2026-12-01&to=tomorrow",
		"?from=2026-12-05&to=2026-12-04", "?from=2026-11-01&to=2026-12-02",
	} {
		if status, body := a.getPayouts(t, shopKey, query); status != http.StatusBadRequest || !strings.Contains(body, `"invalid_request"`) {
			t.Errorf("query %q: %d %s, want 400 invalid_request", query, status, body)
		}
	}
	if got := a.payouts(t, shopKey, "?from=2026-11-01&to=2026-12-01"); got == nil || len(got) != 0 {
		t.Errorf("31 days with no payouts: %v, want an empty list", got)
	}
	if _, body := a.getPayouts(t, shopKey, "?from=2026-12-05&to=2026-12-05"); body != `{"payouts":[]}` {
		t.Errorf("one day with no payouts: %s, want an empty list, never null", body)
	}
}

func TestAcquirerPayouts_ListsCaptureAndRefundLifecycles(t *testing.T) {
	a := newAcq(t)
	networksimtest.SettleDay(t, a.db, "2026-12-04",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612040000001", Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180})
	networksimtest.SettleDay(t, a.db, "2026-12-05",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612040000001", Kind: "refund", AmountMinor: 3000, InterchangeMinor: 54},
		networksimtest.Record{Merchant: otherID, LifecycleID: "202612050000009", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63},
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612050000002", Kind: "purchase", AmountMinor: 2000, InterchangeMinor: 40},
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612050000002", Kind: "purchase", AmountMinor: 1000, InterchangeMinor: 20})
	a.storePayout(t, shopID, "2026-12-04", "confirmed", 10000, 0, 180, hashShop)
	a.storePayout(t, shopID, "2026-12-05", "nothing_due", 3000, 3000, 6, "")

	got := a.payouts(t, shopKey, "?from=2026-12-04&to=2026-12-05")
	if len(got) != 2 || got[0].BusinessDate != "2026-12-04" || got[1].BusinessDate != "2026-12-05" {
		t.Fatalf("payouts %+v, want 2026-12-04 then 2026-12-05", got)
	}
	if !slices.Equal(got[0].CaptureLifecycleIDs, []string{"202612040000001"}) || got[0].RefundLifecycleIDs == nil || len(got[0].RefundLifecycleIDs) != 0 {
		t.Errorf("first day %+v, want its capture and no refund", got[0])
	}
	second := got[1]
	if !slices.Equal(second.CaptureLifecycleIDs, []string{"202612050000002"}) || !slices.Equal(second.RefundLifecycleIDs, []string{"202612040000001"}) {
		t.Errorf("second day captures %v refunds %v, want the twice-captured lifecycle once and the refunded one", second.CaptureLifecycleIDs, second.RefundLifecycleIDs)
	}
	if second.Status != "nothing_due" || second.PayoutMinor != -21 || second.PayoutAddress != "" || second.TxHash != "" {
		t.Errorf("second day %+v, want nothing_due -21 with no address or hash", second)
	}
}

func TestAcquirerPayouts_PendingHidesTxHash(t *testing.T) {
	a := newAcq(t)
	record := func(lifecycle string) networksimtest.Record {
		return networksimtest.Record{Merchant: shopID, LifecycleID: lifecycle, Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180}
	}
	networksimtest.SettleDay(t, a.db, "2026-12-04", record("202612040000001"))
	networksimtest.SettleDay(t, a.db, "2026-12-05", record("202612050000001"))
	a.storePayout(t, shopID, "2026-12-04", "sent", 10000, 0, 180, hashGrocer)
	a.storePayout(t, shopID, "2026-12-05", "pending", 10000, 0, 180, hashShop)

	got := a.payouts(t, shopKey, "?from=2026-12-04&to=2026-12-05")
	if len(got) != 2 {
		t.Fatalf("payouts %+v, want 2", got)
	}
	if got[0].Status != "sent" || got[0].TxHash != hashGrocer {
		t.Errorf("sent payout %+v, want its hash", got[0])
	}
	if got[1].Status != "pending" || got[1].TxHash != "" || got[1].PayoutAddress != "0x90F79bf6EB2c4f870365E785982E1f101E93b906" {
		t.Errorf("pending payout %+v, want its address and no hash", got[1])
	}
}

// lifecyclePayouts reads the control API's payouts of one payment. The route is not in the acquirer contract, so it
// bypasses the contract check.
func (a *acq) lifecyclePayouts(t *testing.T, query string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	a.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/payouts"+query, nil))
	return rec.Code, rec.Body.String()
}

func TestLifecyclePayouts_OnePerDayThePaymentClearedOn(t *testing.T) {
	a := newAcq(t)
	networksimtest.SettleDay(t, a.db, "2026-12-04",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612040000001", Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180},
		networksimtest.Record{Merchant: otherID, LifecycleID: "202612040000002", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63})
	networksimtest.CloseDay(t, a.db, "2026-12-05",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612040000001", Kind: "refund", AmountMinor: 3000, InterchangeMinor: 54})
	a.storePayout(t, shopID, "2026-12-04", "confirmed", 10000, 0, 180, hashShop)
	a.storePayout(t, otherID, "2026-12-04", "confirmed", 5000, 0, 63, hashGrocer)

	status, body := a.lifecyclePayouts(t, "?lifecycle_id=202612040000001")
	var out struct {
		Payouts []struct {
			MerchantID   string    `json:"merchant_id"`
			BusinessDate string    `json:"business_date"`
			Status       string    `json:"status"`
			TxHash       string    `json:"tx_hash"`
			PayoutMinor  int64     `json:"payout_minor"`
			UpdatedAt    time.Time `json:"updated_at"`
		}
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || status != http.StatusOK {
		t.Fatalf("%d %s: %v", status, body, err)
	}
	// The refund's day is not settled yet, so it has no payout row: the other merchant's payout never shows.
	if len(out.Payouts) != 1 || out.Payouts[0].MerchantID != shopID || out.Payouts[0].BusinessDate != "2026-12-04" ||
		out.Payouts[0].Status != "confirmed" || out.Payouts[0].TxHash != hashShop || out.Payouts[0].PayoutMinor != 9770 || out.Payouts[0].UpdatedAt.IsZero() {
		t.Fatalf("payouts %+v, want the shop's 9770 payout of 2026-12-04 only", out.Payouts)
	}

	a.storePayout(t, shopID, "2026-12-05", "nothing_due", 0, 3000, -54, "")
	if _, body := a.lifecyclePayouts(t, "?lifecycle_id=202612040000001"); strings.Count(body, `"business_date"`) != 2 {
		t.Errorf("after the refund day's payout is stored: %s, want both days", body)
	}
	if _, body := a.lifecyclePayouts(t, "?lifecycle_id=202612049999999"); body != `{"payouts":[]}` {
		t.Errorf("unknown payment: %s, want an empty list, never null", body)
	}
}

func TestLifecyclePayouts_PendingHidesTxHashAndBadIDIs400(t *testing.T) {
	a := newAcq(t)
	networksimtest.SettleDay(t, a.db, "2026-12-05",
		networksimtest.Record{Merchant: shopID, LifecycleID: "202612050000001", Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180})
	a.storePayout(t, shopID, "2026-12-05", "pending", 10000, 0, 180, hashShop)
	if _, body := a.lifecyclePayouts(t, "?lifecycle_id=202612050000001"); strings.Contains(body, hashShop) || !strings.Contains(body, `"pending"`) {
		t.Errorf("pending payout: %s, want the status and no hash", body)
	}
	for _, q := range []string{"", "?lifecycle_id=", "?lifecycle_id=abc", "?lifecycle_id=20261205000000"} {
		if status, body := a.lifecyclePayouts(t, q); status != http.StatusBadRequest || !strings.Contains(body, `"invalid_request"`) {
			t.Errorf("query %q: %d %s, want 400 invalid_request", q, status, body)
		}
	}
}
