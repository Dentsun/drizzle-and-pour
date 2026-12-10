package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday/closedaytest"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund/fundtest"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

type seen struct {
	method, path, bearer, idem string
	body                       map[string]any
	query                      string
}

type env struct {
	t          *testing.T
	srv        *httptest.Server
	ledger     *fundtest.Ledger
	dialed     string
	pourDialed string
	dir        string
	vars       map[string]string
	out, err   bytes.Buffer

	mu          sync.Mutex
	requests    []seen
	session     string // the bearer the fake login hands out
	password    string
	cards       int
	refuseLogin bool
	answerFor   func(pan string) string                         // overrides probeCode per card number
	probeCode   string                                          // what a bare authorization answers
	scenario    func(name string, params map[string]any) string // the scenario reply body
	days        []string                                        // the dates /v1/days/close answers with, in turn
	nets        map[string]int64                                // a cut date's net in the close reply and the advice; 527 otherwise
	balances    [][2]int64                                      // posted and held the account read answers in turn, the last repeating
	holds       [][]map[string]any                              // the hold lists /transactions answers in turn, the last repeating
	interchange string                                          // network-sim's interchange mode
	merchantKey string                                          // the outside shop's acquirer key in DRIZZLE_NETWORK_SIM_MERCHANT_KEYS
	scripted    map[string][]scriptedReply                      // "METHOD /path" -> its replies in turn, the last repeating; ahead of every other route
	faults      map[string]any                                  // network-sim's fault switches
	pour        *closedaytest.Pour
	pourOps     *pourOpsFake
	treasury    *treasuryFake
	recon       *reconFake
	dialedOps   map[string]string // service -> the target the command dialed
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), session: uuid.NewString(), password: uuid.NewString(), probeCode: "51",
		merchantKey: uuid.NewString(), scripted: map[string][]scriptedReply{}, ledger: &fundtest.Ledger{}, dialedOps: map[string]string{}}
	e.srv = httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.srv.Close)
	e.vars = map[string]string{"DRIZZLE_ACCOUNTS_URL": e.srv.URL, "DRIZZLE_NETWORK_SIM_URL": e.srv.URL, "DRIZZLE_BANK_SIM_URL": e.srv.URL,
		"DRIZZLE_NETWORK_SIM_MERCHANT_KEYS": "SIMCOFFEE000001=" + uuid.NewString() + ",SHOP30000000001=" + e.merchantKey}
	return e
}

type scriptedReply struct {
	status int
	body   any
}

// on scripts a route's replies, in turn, the last repeating.
func (e *env) on(route string, replies ...scriptedReply) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scripted[route] = replies
}

func (e *env) scriptedFor(route string) (scriptedReply, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.scripted[route]
	if !ok {
		return scriptedReply{}, false
	}
	if len(q) > 1 {
		e.scripted[route] = q[1:]
	}
	return q[0], true
}

func (e *env) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	e.mu.Lock()
	e.requests = append(e.requests, seen{r.Method, r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get("Idempotency-Key"), body, r.URL.RawQuery})
	e.mu.Unlock()
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if s, ok := e.scriptedFor(r.Method + " " + r.URL.Path); ok {
		reply(s.status, s.body)
		return
	}
	loggedIn := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == e.session
	switch {
	case r.URL.Path == "/v1/customers":
		reply(201, map[string]any{"customer_id": "cust-1", "account_id": "acct-1", "email": body["email"]})
	case r.URL.Path == "/v1/sessions" && e.refuseLogin:
		reply(401, map[string]any{"reason": "invalid_credentials", "message": "no"})
	case r.URL.Path == "/v1/sessions":
		reply(200, map[string]any{"access_token": e.session, "token_type": "Bearer", "expires_in": 900})
	case !strings.HasPrefix(r.URL.Path, "/v1/accounts") && !strings.HasPrefix(r.URL.Path, "/v1/cards"):
		e.serveSim(w, r, body)
	case !loggedIn:
		reply(401, map[string]any{"reason": "unauthorized", "message": "bad token"})
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/cards"):
		e.mu.Lock()
		e.cards++
		number := fmt.Sprintf("400000000000%04d", e.cards)
		e.mu.Unlock()
		reply(201, map[string]any{"id": "card-1", "number": number, "expiry": "2912", "status": "active"})
	case r.Method == "PATCH":
		reply(200, map[string]any{"id": "card-1"})
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/sub-accounts"):
		reply(201, map[string]any{
			"subaccount": map[string]any{"id": "sub-1", "status": "active", "allocation": map[string]any{"requested_minor": body["opening_allocation_minor"], "status": "allocated"}},
			"card":       map[string]any{"id": "card-2", "number": "4000000000000002", "expiry": "2912"},
		})
	case strings.HasSuffix(r.URL.Path, "/transactions") && e.holds != nil:
		reply(200, map[string]any{"holds": next(&e.mu, &e.holds), "transactions": []any{}})
	case strings.HasSuffix(r.URL.Path, "/transactions"):
		reply(200, map[string]any{"holds": []map[string]any{{"lifecycle_id": "000000000000001", "held_minor": 450}}, "transactions": []any{}})
	case e.balances != nil:
		b := next(&e.mu, &e.balances)
		reply(200, map[string]any{"id": "acct-1", "posted_minor": b[0], "held_minor": b[1], "available_minor": b[0] - b[1]})
	default:
		reply(200, map[string]any{"id": "acct-1", "posted_minor": 10000, "held_minor": 450, "available_minor": 9550})
	}
}

// next takes the first of a queue of replies, keeping the last one for every later call.
func next[T any](mu *sync.Mutex, q *[]T) T {
	mu.Lock()
	defer mu.Unlock()
	v := (*q)[0]
	if len(*q) > 1 {
		*q = (*q)[1:]
	}
	return v
}

func (e *env) net(date string) int64 {
	if n, ok := e.nets[date]; ok {
		return n
	}
	return 527
}

func (e *env) serveSim(w http.ResponseWriter, r *http.Request, body map[string]any) {
	switch {
	case r.URL.Path == "/v1/authorizations":
		code := e.probeCode
		if e.answerFor != nil {
			code = e.answerFor(fmt.Sprint(body["pan"]))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"lifecycle_id": "000000000000001", "stan": "000001", "response_code": code, "approval_code": "A1B2C3"})
	case r.URL.Path == "/v1/days/close":
		e.mu.Lock()
		if len(e.days) == 0 {
			e.mu.Unlock()
			w.WriteHeader(409)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "date_not_open", "message": "no"})
			return
		}
		date := e.days[0]
		e.days = e.days[1:]
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"business_date": date, "record_count": 2, "net_minor": e.net(date)})
	case r.URL.Path == "/v1/captures":
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"capture_id": "cap-1", "business_date": "2026-12-06"})
	case r.URL.Path == "/v1/refunds":
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"refund_id": "ref-1", "lifecycle_id": body["lifecycle_id"], "business_date": "2026-12-06"})
	case r.URL.Path == "/v1/force-posts":
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"force_post_id": "fp_1", "lifecycle_id": "fp-lifecycle", "business_date": "2026-12-06"})
	case r.URL.Path == "/v1/interchange" && r.Method == "PUT":
		e.mu.Lock()
		e.interchange, _ = body["mode"].(string)
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(body)
	case r.URL.Path == "/v1/interchange":
		e.mu.Lock()
		defer e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"mode": e.interchange})
	case r.URL.Path == "/v1/faults":
		e.mu.Lock()
		defer e.mu.Unlock()
		if r.Method == "PUT" {
			e.faults = body
		}
		_ = json.NewEncoder(w).Encode(e.faults)
	case strings.HasPrefix(r.URL.Path, "/v1/settlement-advice/"):
		date := strings.TrimPrefix(r.URL.Path, "/v1/settlement-advice/")
		_ = json.NewEncoder(w).Encode(map[string]any{"business_date": date, "net_minor": e.net(date)})
	case strings.HasPrefix(r.URL.Path, "/v1/scenarios/"):
		name := strings.TrimPrefix(r.URL.Path, "/v1/scenarios/")
		if e.scenario != nil {
			_, _ = io.WriteString(w, e.scenario(name, body))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"scenario": name, "steps": []map[string]any{
			{"name": "tap", "expected_code": "00", "response_code": "00", "approval_code": "A1B2C3", "lifecycle_id": "000000000000001"}}})
	default:
		w.WriteHeader(404)
	}
}

func (e *env) run(args ...string) int {
	e.t.Helper()
	e.out.Reset()
	e.err.Reset()
	return Run(context.Background(), args, e.deps(&e.out, &e.err))
}

func (e *env) dial(service, target string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dialedOps[service] = target
}

func (e *env) deps(stdout, stderr io.Writer) Deps {
	return Deps{
		Getenv:    func(k string) string { return e.vars[k] },
		HTTP:      e.srv.Client(),
		ConfigDir: e.dir,
		Clock:     clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)),
		DialLedger: func(target string) (fund.Ledger, func() error, error) {
			e.dialed = target
			return e.ledger, func() error { return nil }, nil
		},
		DialPour: func(target string) (closeday.Pour, func() error, error) {
			e.pourDialed = target
			return e.pour, func() error { return nil }, nil
		},
		DialPourOps: func(target string) (PourOps, func() error, error) {
			e.dial("pour", target)
			return e.pourOps, func() error { return nil }, nil
		},
		DialTreasury: func(target string) (Treasury, func() error, error) {
			e.dial("treasury", target)
			return e.treasury, func() error { return nil }, nil
		},
		DialRecon: func(target string) (Recon, func() error, error) {
			e.dial("recon", target)
			return e.recon, func() error { return nil }, nil
		},
		Poll:   time.Nanosecond,
		Stdout: stdout, Stderr: stderr,
	}
}

func (e *env) calls(method, path string) []seen {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []seen
	for _, s := range e.requests {
		if s.method == method && s.path == path {
			out = append(out, s)
		}
	}
	return out
}

func (e *env) login() {
	e.t.Helper()
	if code := e.run("login", "--email", "a@example.test", "--password", e.password); code != 0 {
		e.t.Fatalf("login exited %d: %s", code, e.err.String())
	}
}

func (e *env) mustNotShow(what string, secrets ...string) {
	e.t.Helper()
	for _, s := range secrets {
		if strings.Contains(e.out.String()+e.err.String(), s) {
			e.t.Errorf("%s printed a secret", what)
		}
	}
}

func TestSignup_PrintsTheAccountAndNeverThePassword(t *testing.T) {
	e := newEnv(t)
	if code := e.run("signup", "--email", "a@example.test", "--password", e.password); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if !strings.Contains(e.out.String(), "acct-1") {
		t.Errorf("output %q, want the account id", e.out.String())
	}
	e.mustNotShow("signup", e.password)
	first := e.calls("POST", "/v1/customers")[0]
	e.run("signup", "--email", "a@example.test", "--password", e.password)
	if again := e.calls("POST", "/v1/customers")[1]; first.idem == "" || again.idem != first.idem {
		t.Errorf("Idempotency-Key %q then %q, want the same one for the same email so a retry replays", first.idem, again.idem)
	}
}

func TestLogin_StoresTheSessionPrivatelyAndNeverPrintsIt(t *testing.T) {
	e := newEnv(t)
	e.login()
	e.mustNotShow("login", e.session, e.password)
	path := filepath.Join(e.dir, "session.json")
	raw, err := os.ReadFile(path) //nolint:gosec // a path under t.TempDir()
	if err != nil || !strings.Contains(string(raw), e.session) {
		t.Fatalf("session file: %v, want the session saved under the config dir", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm()&0o077 != 0 && runtime.GOOS != "windows" {
		t.Errorf("session file mode %v, want owner only", info.Mode().Perm())
	}
}

func TestCardIssue_PrintsTheNumberAndSendsTheSession(t *testing.T) {
	e := newEnv(t)
	e.login()
	if code := e.run("card", "issue", "--account", "acct-1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if out := e.out.String(); !strings.Contains(out, "4000000000000001") || !strings.Contains(out, "2912") {
		t.Errorf("output %q, want the card number and expiry", out)
	}
	c := e.calls("POST", "/v1/accounts/acct-1/cards")[0]
	if c.bearer != e.session || c.idem == "" {
		t.Errorf("request %+v, want the stored session and an Idempotency-Key", c)
	}
	e.mustNotShow("card issue", e.session)
}

func TestCommands_NeedALogin(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{"card", "issue", "--account", "a"}, {"status", "--account", "a"}} {
		if code := e.run(args...); code == 0 || !strings.Contains(e.err.String(), "drizzlectl login") {
			t.Errorf("%v: exit %d, stderr %q, want a failure that says to log in", args, code, e.err.String())
		}
	}
	if len(e.requests) != 0 {
		t.Errorf("%d requests sent without a session", len(e.requests))
	}
}

func TestSubaccountCreate_SendsTheAllocationInCents(t *testing.T) {
	e := newEnv(t)
	e.login()
	if code := e.run("sub-account", "create", "--account", "acct-1", "--name", "shopper", "--ref", "sub-ref-1", "--allocate", "20.00"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	body := e.calls("POST", "/v1/accounts/acct-1/sub-accounts")[0].body
	if body["name"] != "shopper" || body["reference"] != "sub-ref-1" || body["opening_allocation_minor"] != float64(2000) {
		t.Errorf("body %v, want name, reference and 2000 cents", body)
	}
	if out := e.out.String(); !strings.Contains(out, "subaccount_id sub-1") || !strings.Contains(out, "4000000000000002") {
		t.Errorf("output %q, want the sub-account id and card number", out)
	}
	if code := e.run("sub-account", "create", "--account", "acct-1", "--name", "n", "--ref", "r", "--allocate", "1.005"); code == 0 {
		t.Error("an allocation of 1.005 was accepted")
	}
	if code := e.run("agent", "create", "--account", "acct-1", "--name", "n", "--ref", "r"); code == 0 {
		t.Error("the removed agent command still runs")
	}
}

func TestFund_PostsTheKeyedAdjustmentAndRepeatsAreOnePosting(t *testing.T) {
	e := newEnv(t)
	args := []string{"fund", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1"}
	for range 2 {
		if code := e.run(args...); code != 0 {
			t.Fatalf("exit %d: %s", code, e.err.String())
		}
		if !strings.Contains(e.out.String(), "tx-fund:demo-1") {
			t.Errorf("output %q, want the transaction id", e.out.String())
		}
	}
	if n := e.ledger.Postings(); n != 1 {
		t.Errorf("%d postings for one --key, want 1", n)
	}
	in := e.ledger.Requests()[0]
	ref := in.GetReference().AsMap()
	if in.GetEntries()[1].GetAccountCode() != "customer:acct-1" || in.GetEntries()[1].GetAmountMinor() != 10000 ||
		ref["reason"] == "" || ref["authorized_by"] == "" {
		t.Errorf("request %v, want 10000 cents to customer:acct-1 with a reason and an author", in)
	}
	if e.dialed != "127.0.0.1:9101" {
		t.Errorf("dialed %q, want the default ledger target", e.dialed)
	}
	e.vars["DRIZZLE_LEDGER_TARGET"] = "ledger:9101"
	e.run(append(args, "--reason", "demo money", "--authorized-by", "denton")...)
	if e.dialed != "ledger:9101" || e.ledger.Requests()[2].GetReference().AsMap()["reason"] != "demo money" {
		t.Errorf("dialed %q, request %v; want the env target and the given reason", e.dialed, e.ledger.Requests()[2])
	}
}

func TestFund_RefusesBadInputBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{
		{"fund", "--account", "acct-1", "--amount", "100.00"},                          // no --key
		{"fund", "--account", "acct-1", "--amount", "1.005", "--key", "k"},             // third decimal
		{"fund", "--account", "acct-1", "--amount", "0", "--key", "k"},                 // not positive
		{"fund", "--amount", "5", "--key", "k"},                                        // no account
		{"fund", "--account", "acct-1", "--amount", "5", "--key", "bad key"},           // not printable ASCII without spaces
		{"fund", "--account", "acct-1", "--amount", "5", "--key", "k", "--reason", ""}, // blank reason
	} {
		if code := e.run(args...); code == 0 {
			t.Errorf("%v exited 0, want a refusal", args)
		}
	}
	if len(e.ledger.Requests()) != 0 || e.dialed != "" {
		t.Errorf("the ledger was reached (%q, %d requests) for input that must be refused", e.dialed, len(e.ledger.Requests()))
	}
}

func TestTap_SendsCentsAndPrintsTheCode(t *testing.T) {
	e := newEnv(t)
	if code := e.run("tap", "--card", "4000000000000001", "--expiry", "2912", "--amount", "4.50"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	c := e.calls("POST", "/v1/authorizations")[0]
	if c.body["amount_minor"] != float64(450) || c.body["pan"] != "4000000000000001" || c.body["merchant_id"] != "SIMCOFFEE000001" || c.idem == "" {
		t.Errorf("request %+v, want 450 cents at the default merchant with an Idempotency-Key", c)
	}
	if !strings.Contains(e.out.String(), "51") {
		t.Errorf("output %q, want the response code", e.out.String())
	}
	e.run("tap", "--card", "4000000000000001", "--expiry", "2912", "--amount", "5", "--merchant", "SIMCASINO000001")
	if m := e.calls("POST", "/v1/authorizations")[1].body["merchant_id"]; m != "SIMCASINO000001" {
		t.Errorf("merchant %v, want the one given", m)
	}
}

func TestStatus_PrintsPostedHeldAvailableAndHolds(t *testing.T) {
	e := newEnv(t)
	e.login()
	if code := e.run("status", "--account", "acct-1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	out := e.out.String()
	for _, want := range []string{"posted 10000", "held 450", "available 9550", "000000000000001"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q, want %q", out, want)
		}
	}
}

func TestFund_ReusedKeyWithAnotherAmountFails(t *testing.T) {
	e := newEnv(t)
	if code := e.run("fund", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1"); code != 0 {
		t.Fatalf("first fund: exit %d: %s", code, e.err.String())
	}
	if code := e.run("fund", "--account", "acct-1", "--amount", "1000.00", "--key", "demo-1"); code == 0 || !strings.Contains(e.err.String(), "different credit") {
		t.Errorf("exit %d, stderr %q; want a failure for a reused key with another amount", code, e.err.String())
	}
}

func TestScenario_ApprovedTap_PreparesAFundedCardThenPlaysIt(t *testing.T) {
	e := newEnv(t)
	if code := e.run("scenario", "approved-tap"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if len(e.calls("POST", "/v1/customers")) != 1 || len(e.calls("POST", "/v1/accounts/acct-1/cards")) != 1 {
		t.Errorf("want one sign-up and one card, got %d and %d", len(e.calls("POST", "/v1/customers")), len(e.calls("POST", "/v1/accounts/acct-1/cards")))
	}
	if e.ledger.Postings() != 1 || e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor() != 10000 {
		t.Errorf("ledger requests %v, want one funding of 10000 cents", e.ledger.Requests())
	}
	played := e.calls("POST", "/v1/scenarios/approved-tap")
	card, _ := played[0].body["card"].(map[string]any)
	if len(played) != 1 || card["pan"] != "4000000000000001" || card["expiry"] != "2912" {
		t.Errorf("scenario calls %+v, want one with the issued card", played)
	}
	if !strings.Contains(e.out.String(), "tap") || !strings.Contains(e.out.String(), "00") {
		t.Errorf("output %q, want the scenario's steps", e.out.String())
	}
	e.mustNotShow("scenario", e.session, e.password)
}

func TestScenario_RaceLastFunds_FundsExactlyOneTap(t *testing.T) {
	e := newEnv(t)
	if code := e.run("scenario", "race-last-funds"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := e.ledger.Requests()[0].GetEntries()[1].GetAmountMinor(); got != 500 {
		t.Errorf("funded %d cents, want 500", got)
	}
	if body := e.calls("POST", "/v1/scenarios/race-last-funds")[0].body; body["amount_minor"] != float64(500) {
		t.Errorf("params %v, want every tap to ask for the 500 funded", body)
	}
}

func TestScenario_RaceLastFunds_FailsWhenTwoTapsAreApproved(t *testing.T) {
	e := newEnv(t)
	e.scenario = func(name string, _ map[string]any) string {
		return `{"scenario":"` + name + `","steps":[{"name":"tap_1","response_code":"00"},{"name":"tap_2","response_code":"00"},{"name":"tap_3","response_code":"51"}]}`
	}
	if code := e.run("scenario", "race-last-funds"); code == 0 || !strings.Contains(e.err.String(), "2 approvals") {
		t.Errorf("exit %d, stderr %q; want a failure naming the two approvals", code, e.err.String())
	}
}

// At card-auth's 80 ms deadline the tail of a same-card burst runs out of time in line and answers 91 (ADR 0119).
func TestScenario_RaceLastFunds_PassesWithTapsDeclined91AtProductionBudgets(t *testing.T) {
	e := newEnv(t)
	e.scenario = func(name string, _ map[string]any) string {
		return `{"scenario":"` + name + `","steps":[{"name":"tap_1","response_code":"00"},{"name":"tap_2","response_code":"51"},{"name":"tap_3","response_code":"91"}]}`
	}
	if code := e.run("scenario", "race-last-funds"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if !strings.Contains(e.out.String(), "1 answered 91") {
		t.Errorf("output %q, want the count of taps answered 91", e.out.String())
	}
}

func TestScenario_RaceLastFunds_FailsWhenATapGetsNoReplyOrAnotherCode(t *testing.T) {
	for _, code := range []string{"", "05"} {
		e := newEnv(t)
		e.scenario = func(name string, _ map[string]any) string {
			return `{"scenario":"` + name + `","steps":[{"name":"tap_1","response_code":"00"},{"name":"tap_2","response_code":"` + code + `"}]}`
		}
		if exit := e.run("scenario", "race-last-funds"); exit == 0 || !strings.Contains(e.err.String(), "tap_2") {
			t.Errorf("code %q: exit %d, stderr %q; want a failure naming tap_2", code, exit, e.err.String())
		}
	}
}

func TestScenario_DuplicateRequest_FailsWhenRepliesDiffer(t *testing.T) {
	e := newEnv(t)
	e.scenario = func(name string, _ map[string]any) string {
		return `{"scenario":"` + name + `","steps":[` +
			`{"name":"send_1","response_code":"00","approval_code":"A1","lifecycle_id":"1"},` +
			`{"name":"send_2","response_code":"00","approval_code":"B2","lifecycle_id":"1"}]}`
	}
	if code := e.run("scenario", "duplicate-request"); code == 0 || !strings.Contains(e.err.String(), "send_2") {
		t.Errorf("exit %d, stderr %q; want a failure naming send_2", code, e.err.String())
	}
}

func TestScenario_DeclineMatrix_PreparesFourCardsAndTheirRules(t *testing.T) {
	e := newEnv(t)
	e.scenario = func(name string, _ map[string]any) string {
		return `{"scenario":"` + name + `","steps":[{"name":"x","expected_code":"14","response_code":"14"}]}`
	}
	codes := map[string]string{"4000000000000001": "51", "4000000000000002": "62", "4000000000000003": "57", "4000000000000004": "61"}
	e.answerFor = func(pan string) string { return codes[pan] }
	if code := e.run("scenario", "decline-matrix"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if n := len(e.calls("POST", "/v1/accounts/acct-1/cards")); n != 4 {
		t.Errorf("%d cards issued, want 4", n)
	}
	patches := e.calls("PATCH", "/v1/cards/card-1")
	if len(patches) != 3 {
		t.Fatalf("%d card patches, want freeze, blocked category and daily limit", len(patches))
	}
	body := e.calls("POST", "/v1/scenarios/decline-matrix")[0].body
	if body["available_minor"] != float64(10000) || body["daily_limit_minor"] != float64(5000) {
		t.Errorf("params %v, want 10000 available and a 5000 daily limit", body)
	}
	for _, k := range []string{"plain", "frozen", "blocked_category", "daily_limit"} {
		if _, ok := body[k].(map[string]any); !ok {
			t.Errorf("params lack the %s card", k)
		}
	}
}

func TestScenario_WaitsUntilPolicyKnowsTheCard(t *testing.T) {
	e := newEnv(t)
	var taps atomic.Int32
	e.answerFor = func(string) string {
		if taps.Add(1) < 3 {
			return "14" // policy has not seen the card yet
		}
		return "51"
	}
	if code := e.run("scenario", "approved-tap"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if n := taps.Load(); n != 3 {
		t.Errorf("%d taps before the scenario, want 3 (two 14, then the 51 it waits for)", n)
	}
	if len(e.ledger.Requests()) != 1 {
		t.Errorf("%d fundings, want 1", len(e.ledger.Requests()))
	}
}

func TestScenario_GivesUpWhenPolicyNeverCatchesUp(t *testing.T) {
	e := newEnv(t)
	e.answerFor = func(string) string { return "14" }
	if code := e.run("scenario", "approved-tap"); code == 0 || len(e.ledger.Requests()) != 0 || len(e.calls("POST", "/v1/scenarios/approved-tap")) != 0 {
		t.Errorf("exit %d, %d fundings: want a failure before any funding or scenario", code, len(e.ledger.Requests()))
	}
}

func TestScenario_FailsWhenAStepAnswersADifferentCode(t *testing.T) {
	e := newEnv(t)
	e.scenario = func(name string, _ map[string]any) string {
		return `{"scenario":"` + name + `","steps":[{"name":"tap","expected_code":"00","response_code":"05"}]}`
	}
	if code := e.run("scenario", "approved-tap"); code == 0 {
		t.Error("exit 0 although a step answered 05 where 00 was expected")
	}
	if !strings.Contains(e.err.String(), "05") {
		t.Errorf("stderr %q, want the unexpected code named", e.err.String())
	}
}

func TestScenario_UnknownNameSendsNothing(t *testing.T) {
	e := newEnv(t)
	if code := e.run("scenario", "nope"); code == 0 || len(e.requests) != 0 {
		t.Errorf("exit %d with %d requests, want a refusal before any request", code, len(e.requests))
	}
}

func TestRun_UnknownCommandPrintsUsage(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{}, {"nope"}, {"card"}, {"card", "nope"}} {
		if code := e.run(args...); code != 2 || !strings.Contains(e.err.String(), "usage") {
			t.Errorf("%v: exit %d, stderr %q, want exit 2 and the usage", args, code, e.err.String())
		}
	}
}

func TestRun_APIRefusalIsShownWithoutTheRequestBody(t *testing.T) {
	e := newEnv(t)
	e.session = "stale"
	e.login() // stores "stale"
	e.session = uuid.NewString()
	if code := e.run("status", "--account", "acct-1"); code == 0 {
		t.Fatal("exit 0 on a 401")
	}
	if !strings.Contains(e.err.String(), "unauthorized") || !strings.Contains(e.err.String(), "drizzlectl login") {
		t.Errorf("stderr %q, want the reason and a hint to log in again", e.err.String())
	}
}

func TestLogin_WrongPasswordDoesNotAskToLogInAgain(t *testing.T) {
	e := newEnv(t)
	e.refuseLogin = true
	if code := e.run("login", "--email", "a@example.test", "--password", e.password); code == 0 {
		t.Fatal("exit 0 on a 401")
	}
	if strings.Contains(e.err.String(), "login again") || !strings.Contains(e.err.String(), "invalid_credentials") {
		t.Errorf("stderr %q, want the reason and no hint to log in again", e.err.String())
	}
}
