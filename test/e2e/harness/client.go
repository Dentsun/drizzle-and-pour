package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

// Customer is a signed-up customer with a session.
type Customer struct {
	AccountID string
	LedgerKey string // the ledger account code, customer:<account id>
	session   string
}

// Card is an issued card. Number is known only from the reply that issued it.
type Card struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Expiry string `json:"expiry"`
}

// Balance is an account's balance in minor units.
type Balance struct {
	Posted    int64 `json:"posted_minor"`
	Held      int64 `json:"held_minor"`
	Available int64 `json:"available_minor"`
	Overdrawn bool  `json:"overdrawn"`
}

// Hold is an active hold from the account's activity list.
type Hold struct {
	LifecycleID string `json:"lifecycle_id"`
	HeldMinor   int64  `json:"held_minor"`
}

// Outcome mirrors network-sim's reply to one message.
type Outcome struct {
	LifecycleID         string `json:"lifecycle_id"`
	STAN                string `json:"stan"`
	ResponseCode        string `json:"response_code"`
	ApprovalCode        string `json:"approval_code"`
	TimedOut            bool   `json:"timed_out"`
	TimeoutReversalCode string `json:"timeout_reversal_code"`
}

// Step is one message of a scenario.
type Step struct {
	Name         string `json:"name"`
	ExpectedCode string `json:"expected_code"`
	Outcome
}

// Scenario is network-sim's reply to a scenario call.
type Scenario struct {
	Scenario string `json:"scenario"`
	Steps    []Step `json:"steps"`
}

// Codes lists the response codes of the steps, in order.
func (s Scenario) Codes() []string {
	out := make([]string, len(s.Steps))
	for i, st := range s.Steps {
		out[i] = st.ResponseCode
	}
	return out
}

// CheckExpected fails the test for every step whose script names a code the issuer did not answer.
func (s Scenario) CheckExpected(t testing.TB) {
	t.Helper()
	for _, st := range s.Steps {
		if st.ExpectedCode != "" && st.ResponseCode != st.ExpectedCode {
			t.Errorf("%s / %s: answered %q, the scenario expects %q", s.Scenario, st.Name, st.ResponseCode, st.ExpectedCode)
		}
	}
}

// Show prints a scenario's replies, so a run of make test-e2e shows what each one answered.
func (s Scenario) Show(t testing.TB) {
	t.Helper()
	for _, st := range s.Steps {
		t.Logf("%s / %s: code %q approval %q lifecycle %s stan %s timed_out=%v timeout_reversal=%q",
			s.Scenario, st.Name, st.ResponseCode, st.ApprovalCode, st.LifecycleID, st.STAN, st.TimedOut, st.TimeoutReversalCode)
	}
}

func call(t testing.TB, method, url, bearer string, body any, want int, into any) {
	t.Helper()
	callWithin(t, 2*time.Minute, method, url, bearer, body, want, into)
}

func callWithin(t testing.TB, timeout time.Duration, method, url, bearer string, body any, want int, into any) {
	t.Helper()
	callRaw(t, timeout, method, url, bearer, "", body, want, into)
}

// callRaw is call with an explicit Idempotency-Key on a POST (a new one when key is empty); it also returns the raw reply body.
func callRaw(t testing.TB, timeout time.Duration, method, url, bearer, key string, body any, want int, into any) []byte {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if method == http.MethodPost {
		if key == "" {
			key = uuid.NewString()
		}
		req.Header.Set("Idempotency-Key", key)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, url, resp.StatusCode, want, got)
	}
	if into != nil {
		if err := json.Unmarshal(got, into); err != nil {
			t.Fatalf("%s %s: %v: %s", method, url, err, got)
		}
	}
	return got
}

// NewCustomer signs a customer up and logs in.
func (s *Stack) NewCustomer(t testing.TB) Customer {
	t.Helper()
	creds := map[string]string{"email": uuid.NewString() + "@example.test", "password": randomHex(16)}
	var cust struct {
		AccountID string `json:"account_id"`
	}
	call(t, http.MethodPost, s.AccountsURL+"/v1/customers", "", creds, http.StatusCreated, &cust)
	var sess struct {
		AccessToken string `json:"access_token"`
	}
	call(t, http.MethodPost, s.AccountsURL+"/v1/sessions", "", creds, http.StatusOK, &sess)
	return Customer{AccountID: cust.AccountID, LedgerKey: "customer:" + cust.AccountID, session: sess.AccessToken}
}

// IssueCard issues a card on the customer's account.
func (s *Stack) IssueCard(t testing.TB, c Customer) Card {
	t.Helper()
	var card Card
	call(t, http.MethodPost, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/cards", c.session, nil, http.StatusCreated, &card)
	if card.Number == "" {
		t.Fatal("the issuing reply carried no card number")
	}
	return card
}

// PatchCard changes a card: status, limits or blocked categories.
func (s *Stack) PatchCard(t testing.TB, c Customer, card Card, patch map[string]any) {
	t.Helper()
	call(t, http.MethodPatch, s.AccountsURL+"/v1/cards/"+card.ID, c.session, patch, http.StatusOK, nil)
}

// Balance reads the account's balance through the public API.
func (s *Stack) Balance(t testing.TB, c Customer) Balance {
	t.Helper()
	var b Balance
	call(t, http.MethodGet, s.AccountsURL+"/v1/accounts/"+c.AccountID, c.session, nil, http.StatusOK, &b)
	return b
}

// AccountRead is the account read's raw reply, what the cardholder's page is built from.
func (s *Stack) AccountRead(t testing.TB, c Customer) string {
	t.Helper()
	return string(callRaw(t, 2*time.Minute, http.MethodGet, s.AccountsURL+"/v1/accounts/"+c.AccountID, c.session, "", nil, http.StatusOK, nil))
}

// CustomerDepositAddress asks accounts-api for the account's deposit address with the customer's token, wants the
// status want, and returns the raw reply.
func (s *Stack) CustomerDepositAddress(t testing.TB, c Customer, want int) string {
	t.Helper()
	return string(callRaw(t, 2*time.Minute, http.MethodGet, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/deposit-address", c.session, "", nil, want, nil))
}

// TrialBalance reads the whole ledger's trial balance (INV-2).
func (s *Stack) TrialBalance(t testing.TB) *ledgerv1.TrialBalanceResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tb, err := s.Ledger.TrialBalance(ctx, &ledgerv1.TrialBalanceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// Holds lists the account's active holds.
func (s *Stack) Holds(t testing.TB, c Customer) []Hold {
	t.Helper()
	var page struct {
		Holds []Hold `json:"holds"`
	}
	call(t, http.MethodGet, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/transactions", c.session, nil, http.StatusOK, &page)
	return page.Holds
}

// Scenario plays a named network-sim scenario.
func (s *Stack) Scenario(t testing.TB, name string, params any) Scenario {
	t.Helper()
	var res Scenario
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/scenarios/"+name, "", params, http.StatusOK, &res)
	res.Show(t)
	res.CheckExpected(t)
	return res
}

// Authorize sends one 0100 through network-sim.
func (s *Stack) Authorize(t testing.TB, card Card, amountMinor int64, merchantID string) Outcome {
	t.Helper()
	var o Outcome
	body := map[string]any{"pan": card.Number, "expiry": card.Expiry, "amount_minor": amountMinor, "merchant_id": merchantID}
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/authorizations", "", body, http.StatusOK, &o)
	return o
}

// AuthorizeKeyed is Authorize under the caller's Idempotency-Key, so sending it again replays the first reply. It returns
// an error instead of failing the test, so a burst can call it from many goroutines.
func (s *Stack) AuthorizeKeyed(ctx context.Context, key string, card Card, amountMinor int64, merchantID string) (Outcome, error) {
	var o Outcome
	body, err := json.Marshal(map[string]any{"pan": card.Number, "expiry": card.Expiry, "amount_minor": amountMinor, "merchant_id": merchantID})
	if err != nil {
		return o, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.NetworkSimURL+"/v1/authorizations", bytes.NewReader(body))
	if err != nil {
		return o, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return o, err
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return o, fmt.Errorf("POST /v1/authorizations: status %d: %s", resp.StatusCode, got)
	}
	return o, json.Unmarshal(got, &o)
}

// Reverse sends one 0400 through network-sim.
func (s *Stack) Reverse(t testing.TB, lifecycleID string) Outcome {
	t.Helper()
	var o Outcome
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/reversals", "", map[string]any{"lifecycle_id": lifecycleID}, http.StatusOK, &o)
	return o
}

// ProbeUntil taps an unfunded card until the issuer answers want. policy learns a card and its changes from Kafka, so
// there is nothing to read that says it has caught up; an unfunded tap that is declined by the rule under test proves
// it has, and an unfunded tap can never leave a hold (the ledger refuses it with 51 before any hold exists).
func (s *Stack) ProbeUntil(t testing.TB, card Card, amountMinor int64, merchantID, want string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		if last = s.Authorize(t, card, amountMinor, merchantID).ResponseCode; last == want {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("policy did not reach code %s for the card within 60s (last answer %q): the events may not be flowing, check make connectors", want, last)
}

// Eventually polls cond until it is true or the time is up.
func Eventually(t testing.TB, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not true within %s", what, within)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// LoadCard is a card for the load generator to tap.
type LoadCard struct {
	PAN    string `json:"pan"`
	Expiry string `json:"expiry"`
}

// LoadRequest is the body of network-sim's POST /v1/load.
type LoadRequest struct {
	Cards           []LoadCard `json:"cards"`
	RatePerSecond   int        `json:"rate_per_second"`
	DurationSeconds int        `json:"duration_seconds"`
	AmountMinor     int64      `json:"amount_minor"`
}

// LoadResult is network-sim's report of a load run, as written to the results file.
type LoadResult struct {
	RatePerSecond   int            `json:"rate_per_second"`
	DurationSeconds int            `json:"duration_seconds"`
	Planned         int            `json:"planned"`
	Sent            int            `json:"sent"`
	Approved        int            `json:"approved"`
	Declined        int            `json:"declined"`
	Errors          int            `json:"errors"`
	ResponseCodes   map[string]int `json:"response_codes"`
	Latency         struct {
		P50 float64 `json:"p50"`
		P95 float64 `json:"p95"`
		P99 float64 `json:"p99"`
		Max float64 `json:"max"`
	} `json:"latency_ms"`
	ElapsedMs int64 `json:"elapsed_ms"`
	MaxLagMs  int64 `json:"max_lag_ms"`
}

// RunLoad asks network-sim for a load run and waits for its report, which takes as long as the run.
func (s *Stack) RunLoad(t testing.TB, req LoadRequest) LoadResult {
	t.Helper()
	var res LoadResult
	callWithin(t, time.Duration(req.DurationSeconds)*time.Second+2*time.Minute, http.MethodPost, s.NetworkSimURL+"/v1/load", "", req, http.StatusOK, &res)
	return res
}
