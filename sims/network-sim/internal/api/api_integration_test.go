//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/load"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

func TestMain(m *testing.M) { os.Exit(networksimtest.Main(m)) }

const tap = `{"pan":"9999420000000012","expiry":"2912","amount_minor":450,"merchant_id":"SIMCOFFEE000001"}`

type env struct {
	db      *networksimtest.DB
	issuer  *networksimtest.Issuer
	handler *Handler
	srv     http.Handler
	clock   *clock.Fake
}

func newEnv(t *testing.T) *env { return newEnvWithPool(t, 4) }

// newEnvWithPool is newEnv on a pool of at most conns connections, for a test that needs the pool to run out.
func newEnvWithPool(t *testing.T, conns int32) *env {
	t.Helper()
	db := networksimtest.New(t)
	issuer := networksimtest.StartIssuer(t)
	clk := clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC))
	pool := db.AppPool(conns)
	// Interchange starts off so the clearing tests' nets are the amounts; the interchange tests switch it.
	s, err := sim.New(pool, clk, issuer.Dial(t), sim.Options{AcquirerID: "100001", ReplyTimeout: time.Second, Interchange: "off"})
	if err != nil {
		t.Fatal(err)
	}
	h := New(s, pool, clk)
	return &env{db: db, issuer: issuer, handler: h, srv: h.Routes(), clock: clk}
}

// do returns the status and body; the key is sent only when not empty.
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

func (e *env) sent(mti string) int {
	n := 0
	for _, s := range e.issuer.Received() {
		if strings.HasPrefix(s, mti) {
			n++
		}
	}
	return n
}

func call(e *env, path, key, body string) func() (string, error) {
	return func() (string, error) {
		status, got := e.do(http.MethodPost, path, key, body)
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, got)
		}
		return got, nil
	}
}

func TestAuthorizations_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, call(e, "/v1/authorizations", "k1", tap))
	if n, a := e.sent("0100"), e.count(t, "authorizations"); n != 1 || a != 1 {
		t.Errorf("%d 0100 messages and %d authorizations for one key, want 1 each", n, a)
	}
}

func TestAuthorizations_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 8, call(e, "/v1/authorizations", "k1", tap))
	if n, a := e.sent("0100"), e.count(t, "authorizations"); n != 1 || a != 1 {
		t.Errorf("%d 0100 messages and %d authorizations for one key under 8 concurrent calls, want 1 each", n, a)
	}
}

func TestReversals_Duplicate(t *testing.T) {
	e := newEnv(t)
	_, body := e.do(http.MethodPost, "/v1/authorizations", "auth", tap)
	var o sim.Outcome
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		t.Fatal(err)
	}
	idempotencytest.Duplicate(t, call(e, "/v1/reversals", "rev", `{"lifecycle_id":"`+o.LifecycleID+`"}`))
	if n := e.sent("0400"); n != 1 {
		t.Errorf("%d 0400 messages for one key, want 1", n)
	}
}

func TestReversals_Concurrent(t *testing.T) {
	e := newEnv(t)
	_, body := e.do(http.MethodPost, "/v1/authorizations", "auth", tap)
	var o sim.Outcome
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		t.Fatal(err)
	}
	idempotencytest.Concurrent(t, 8, call(e, "/v1/reversals", "rev", `{"lifecycle_id":"`+o.LifecycleID+`"}`))
	if n := e.sent("0400"); n != 1 {
		t.Errorf("%d 0400 messages for one key under 8 concurrent calls, want 1", n)
	}
}

func TestScenarios_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, call(e, "/v1/scenarios/approved-tap", "s1", `{"card":{"pan":"9999420000000012","expiry":"2912"}}`))
	if n := e.sent("0100"); n != 1 {
		t.Errorf("%d 0100 messages for one scenario key, want 1", n)
	}
}

func TestScenarios_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 6, call(e, "/v1/scenarios/approved-tap", "s1", `{"card":{"pan":"9999420000000012","expiry":"2912"}}`))
	if n := e.sent("0100"); n != 1 {
		t.Errorf("%d 0100 messages for one scenario key under 6 concurrent calls, want 1", n)
	}
}

func TestAuthorizations_SameBodyReorderedIsTheSameRequest(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPost, "/v1/authorizations", "k1", tap)
	status, _ := e.do(http.MethodPost, "/v1/authorizations", "k1",
		`{ "merchant_id":"SIMCOFFEE000001", "amount_minor":450, "expiry":"2912", "pan":"9999420000000012" }`)
	if status != http.StatusOK || e.sent("0100") != 1 {
		t.Errorf("status %d and %d 0100 messages, want the stored reply and one message", status, e.sent("0100"))
	}
}

func TestAuthorizations_SameKeyOtherBody_409(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPost, "/v1/authorizations", "k1", tap)
	status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", strings.Replace(tap, "450", "451", 1))
	if status != http.StatusConflict || !strings.Contains(body, "idempotency_conflict") || e.sent("0100") != 1 {
		t.Errorf("status %d %s, %d messages; want 409 idempotency_conflict and no second message", status, body, e.sent("0100"))
	}
}

func TestAuthorizations_MissingOrBadKey_400(t *testing.T) {
	e := newEnv(t)
	for _, key := range []string{"", "has space", strings.Repeat("k", 256)} {
		if status, _ := e.do(http.MethodPost, "/v1/authorizations", key, tap); status != http.StatusBadRequest {
			t.Errorf("key %q: status %d, want 400", key, status)
		}
	}
	if e.sent("0100") != 0 {
		t.Error("a request without a valid key reached the issuer")
	}
}

// A failed request leaves nothing stored, so the same key can be used again once the cause is fixed.
func TestAuthorizations_FailureIsNotStored(t *testing.T) {
	e := newEnv(t)
	bad := strings.Replace(tap, "SIMCOFFEE000001", "NOSUCHMERCHANT", 1)
	for range 2 {
		status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", bad)
		if status != http.StatusNotFound || !strings.Contains(body, `"error":"not_found"`) {
			t.Fatalf("status %d %s, want 404 not_found", status, body)
		}
	}
	if n := e.count(t, "idempotency_replies"); n != 0 {
		t.Errorf("%d claims left after failures, want 0", n)
	}
	if status, _ := e.do(http.MethodPost, "/v1/authorizations", "k1", tap); status != http.StatusOK {
		t.Errorf("the key could not be reused after a failure: status %d", status)
	}
}

func TestAuthorizations_ErrorNamesNoCardNumber(t *testing.T) {
	e := newEnv(t)
	status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", strings.Replace(tap, "9999420000000012", "99994200000000x2", 1))
	if status != http.StatusBadRequest || strings.Contains(body, "99994200000000x2") {
		t.Errorf("status %d %s, want 400 without the number", status, body)
	}
}

// A claim whose owner died has no reply and never will: after staleAfter a retry runs the request itself.
func TestAuthorizations_AbandonedClaim_IsTakenOver(t *testing.T) {
	e := newEnv(t)
	fp, err := fingerprint([]byte(tap))
	if err != nil {
		t.Fatal(err)
	}
	e.handler.staleAfter = time.Minute
	_, err = e.db.Owner.Exec(context.Background(),
		"insert into idempotency_replies (scope, key, fingerprint, claimed_at) values ('POST /v1/authorizations', 'k1', $1, $2)",
		fp, e.clock.Now().Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", tap); status != http.StatusOK || e.sent("0100") != 1 {
		t.Errorf("status %d %s, %d messages; want the retry to run the request once", status, body, e.sent("0100"))
	}
}

func TestFaults_PutThenGet(t *testing.T) {
	e := newEnv(t)
	if status, body := e.do(http.MethodPut, "/v1/faults", "", `{"lose_replies":true}`); status != http.StatusOK || !strings.Contains(body, `true`) {
		t.Fatalf("put: %d %s", status, body)
	}
	if _, body := e.do(http.MethodGet, "/v1/faults", "", ""); !strings.Contains(body, `"lose_replies":true`) {
		t.Errorf("get: %s, want the switch on", body)
	}
	if status, _ := e.do(http.MethodPut, "/v1/faults", "", `{"surprise":true}`); status != http.StatusBadRequest {
		t.Errorf("an unknown switch: status %d, want 400", status)
	}
}

func putFaults(e *env, body string) func() (string, error) {
	return func() (string, error) {
		status, got := e.do(http.MethodPut, "/v1/faults", "", body)
		if status != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", status, got)
		}
		return got, nil
	}
}

const allNetworkFaults = `{"lose_replies":true,"slow_replies_ms":250,"duplicate_messages":true}`

func TestFaults_PutTwice_SameSwitches(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, putFaults(e, allNetworkFaults))
	_, body := e.do(http.MethodGet, "/v1/faults", "", "")
	for _, want := range []string{`"lose_replies":true`, `"slow_replies_ms":250`, `"duplicate_messages":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("get: %s, want %s", body, want)
		}
	}
	// Replace semantics: a switch left out is off.
	e.do(http.MethodPut, "/v1/faults", "", `{"slow_replies_ms":40}`)
	if _, body := e.do(http.MethodGet, "/v1/faults", "", ""); !strings.Contains(body, `"slow_replies_ms":40`) ||
		!strings.Contains(body, `"duplicate_messages":false`) || !strings.Contains(body, `"lose_replies":false`) {
		t.Errorf("after a PUT naming only slow_replies_ms: %s, want the other switches off", body)
	}
	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	if _, body := e.do(http.MethodGet, "/v1/faults", "", ""); !strings.Contains(body, `"slow_replies_ms":0`) {
		t.Errorf("after an empty PUT: %s, want every switch off", body)
	}
}

func TestFaults_PutConcurrent_SameSwitches(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 8, putFaults(e, allNetworkFaults))
}

func TestFaults_SlowRepliesOutOfRange_400AndUnchanged(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPut, "/v1/faults", "", `{"slow_replies_ms":40}`)
	for _, ms := range []string{"-1", "60001"} {
		if status, body := e.do(http.MethodPut, "/v1/faults", "", `{"slow_replies_ms":`+ms+`}`); status != http.StatusBadRequest {
			t.Errorf("slow_replies_ms %s: %d %s, want 400", ms, status, body)
		}
	}
	if _, body := e.do(http.MethodGet, "/v1/faults", "", ""); !strings.Contains(body, `"slow_replies_ms":40`) {
		t.Errorf("get: %s, want the switches a refused PUT left alone", body)
	}
}

func TestScenarios_UnknownName_404(t *testing.T) {
	e := newEnv(t)
	if status, body := e.do(http.MethodPost, "/v1/scenarios/nope", "k1", `{}`); status != http.StatusNotFound || !strings.Contains(body, "not_found") {
		t.Errorf("status %d %s, want 404 not_found", status, body)
	}
}

// Once the 0100 has gone out the call ends in a stored 2xx reply, so a retry under the same key cannot send a second
// one. Here the answer cannot be recorded.
func TestAuthorizations_AnswerNotRecorded_StillStoresTheReply(t *testing.T) {
	e := newEnv(t)
	_, err := e.db.Owner.Exec(context.Background(), `
		create function refuse_answer() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$;
		create trigger refuse_answer before update on authorizations for each row when (new.status = 'answered') execute function refuse_answer();`)
	if err != nil {
		t.Fatal(err)
	}
	status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", tap)
	if status != http.StatusOK || !strings.Contains(body, `"response_code":"00"`) {
		t.Fatalf("status %d %s, want 200 with the issuer's answer", status, body)
	}
	if again, got := e.do(http.MethodPost, "/v1/authorizations", "k1", tap); again != http.StatusOK || got != body || e.sent("0100") != 1 {
		t.Errorf("retry: status %d, %d 0100 messages, want the stored reply and one message", again, e.sent("0100"))
	}
}

// brokenIssuer takes every message and then fails the way a connection that closed mid-send does.
type brokenIssuer struct{ sends atomic.Int32 }

func (b *brokenIssuer) Send(context.Context, *moov.Message) (*moov.Message, error) {
	b.sends.Add(1)
	return nil, iso8583.ErrClosed
}

func TestAuthorizations_ConnectionClosedAfterSend_IsATimeoutAndIsStored(t *testing.T) {
	db := networksimtest.New(t)
	clk := clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC))
	pool := db.AppPool(4)
	broken := &brokenIssuer{}
	s, err := sim.New(pool, clk, broken, sim.Options{AcquirerID: "100001", ReplyTimeout: time.Second, RetryPause: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{db: db, srv: New(s, pool, clk).Routes()}
	status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", tap)
	if status != http.StatusOK || !strings.Contains(body, `"timed_out":true`) {
		t.Fatalf("status %d %s, want 200 with timed_out", status, body)
	}
	sent := broken.sends.Load()
	if again, got := e.do(http.MethodPost, "/v1/authorizations", "k1", tap); again != http.StatusOK || got != body || broken.sends.Load() != sent {
		t.Errorf("retry: status %d, %d sends after %d, want the stored reply and no new message", again, broken.sends.Load(), sent)
	}
}

// A reversal that meets a closed connection is an unanswered reversal like any other: stored as timed_out, so a repeat
// under the same key replays it and sends nothing (ADR 0062).
func TestReversals_ConnectionClosed_IsATimeoutAndIsStored(t *testing.T) {
	e := newEnv(t)
	_, body := e.do(http.MethodPost, "/v1/authorizations", "auth", tap)
	var o sim.Outcome
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		t.Fatal(err)
	}
	broken := &brokenIssuer{}
	s, err := sim.New(e.db.AppPool(4), e.clock, broken, sim.Options{AcquirerID: "100001", ReplyTimeout: time.Second, RetryPause: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.srv = New(s, e.db.AppPool(4), e.clock).Routes()
	rev := `{"lifecycle_id":"` + o.LifecycleID + `"}`
	status, got := e.do(http.MethodPost, "/v1/reversals", "rev", rev)
	if status != http.StatusOK || !strings.Contains(got, `"timed_out":true`) {
		t.Fatalf("status %d %s, want 200 with timed_out", status, got)
	}
	sent := broken.sends.Load()
	if again, replay := e.do(http.MethodPost, "/v1/reversals", "rev", rev); again != http.StatusOK || replay != got || broken.sends.Load() != sent {
		t.Errorf("retry: status %d, %d sends after %d, want the stored reply and no new message", again, broken.sends.Load(), sent)
	}
}

const loadBody = `{"cards":[{"pan":"9999420000000012","expiry":"2912"}],"rate_per_second":5,"duration_seconds":1}`

func TestLoad_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, call(e, "/v1/load", "k1", loadBody))
	if n, a := e.sent("0100"), e.count(t, "authorizations"); n != 5 || a != 5 {
		t.Errorf("%d 0100 messages and %d authorizations for one key, want 5 each (one run)", n, a)
	}
}

func TestLoad_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 4, call(e, "/v1/load", "k1", loadBody))
	if n, a := e.sent("0100"), e.count(t, "authorizations"); n != 5 || a != 5 {
		t.Errorf("%d 0100 messages and %d authorizations for one key under 4 concurrent calls, want 5 each (one run)", n, a)
	}
}

func TestLoad_ReportsTheResultAsJSON(t *testing.T) {
	e := newEnv(t)
	status, body := e.do(http.MethodPost, "/v1/load", "k1", loadBody)
	var res struct {
		Planned, Sent, Approved, Errors int
		Latency                         struct{ P50, P99, Max float64 } `json:"latency_ms"`
		ResponseCodes                   map[string]int                  `json:"response_codes"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil || status != http.StatusOK {
		t.Fatalf("status %d: %s (%v)", status, body, err)
	}
	if res.Planned != 5 || res.Sent != 5 || res.Approved != 5 || res.Errors != 0 || res.ResponseCodes["00"] != 5 {
		t.Errorf("result %s, want 5 planned, sent and approved with code 00", body)
	}
}

func TestLoad_BadBody_400AndNothingSent(t *testing.T) {
	e := newEnv(t)
	for _, body := range []string{
		`{"cards":[],"rate_per_second":5,"duration_seconds":1}`,
		`{"cards":[{"pan":"9999420000000012","expiry":"2912"}],"rate_per_second":0,"duration_seconds":1}`,
		`{"cards":[{"pan":"9999420000000012","expiry":"2912"}],"rate_per_second":5,"duration_seconds":1,"surprise":1}`,
	} {
		if status, got := e.do(http.MethodPost, "/v1/load", "k1", body); status != http.StatusBadRequest {
			t.Errorf("status %d for %s: %s, want 400", status, body, got)
		}
	}
	if n := e.sent("0100"); n != 0 {
		t.Errorf("%d messages sent for refused requests, want none", n)
	}
}

// A run can outlast the ordinary stale window, so a duplicate sent during one must not take its claim over.
func TestLoad_ClaimOlderThanTheOrdinaryWindow_IsNotTakenOver(t *testing.T) {
	e := newEnv(t)
	fp, err := fingerprint([]byte(loadBody))
	if err != nil {
		t.Fatal(err)
	}
	e.handler.staleAfter = time.Minute
	_, err = e.db.Owner.Exec(context.Background(),
		"insert into idempotency_replies (scope, key, fingerprint, claimed_at) values ('POST /v1/load', 'k1', $1, $2)",
		fp, e.clock.Now().Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	e.handler.poll = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/load", strings.NewReader(loadBody))
	req.Header.Set("Idempotency-Key", "k1")
	e.srv.ServeHTTP(httptest.NewRecorder(), req)
	if n := e.sent("0100"); n != 0 {
		t.Errorf("%d messages sent: the duplicate took over a claim that may belong to a live run", n)
	}
}

// A claim older than the extended window has no live owner even for a load run, so a retry takes it over.
func TestLoad_ClaimOlderThanTheExtendedWindow_IsTakenOver(t *testing.T) {
	e := newEnv(t)
	fp, err := fingerprint([]byte(loadBody))
	if err != nil {
		t.Fatal(err)
	}
	e.handler.staleAfter = time.Minute
	_, err = e.db.Owner.Exec(context.Background(),
		"insert into idempotency_replies (scope, key, fingerprint, claimed_at) values ('POST /v1/load', 'k1', $1, $2)",
		fp, e.clock.Now().Add(-time.Minute-(load.MaxSeconds+1)*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if status, body := e.do(http.MethodPost, "/v1/load", "k1", loadBody); status != http.StatusOK || e.sent("0100") != 5 {
		t.Errorf("status %d %s, %d messages; want the retry to run the load once", status, body, e.sent("0100"))
	}
}

func TestLoad_UnknownMerchant_404AndNothingSent(t *testing.T) {
	e := newEnv(t)
	body := `{"cards":[{"pan":"9999420000000012","expiry":"2912"}],"rate_per_second":5,"duration_seconds":1,"merchant_id":"NOSUCHMERCHANT1"}`
	if status, got := e.do(http.MethodPost, "/v1/load", "k1", body); status != http.StatusNotFound || e.sent("0100") != 0 {
		t.Errorf("status %d %s, %d messages; want 404 and none sent", status, got, e.sent("0100"))
	}
}
