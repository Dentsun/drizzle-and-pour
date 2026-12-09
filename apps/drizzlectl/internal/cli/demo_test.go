package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
)

// fakeBank is bank-sim's POST /v1/transfers: one transfer per Idempotency-Key (201 the first time, 200 after), a 409 for
// the same key with another amount, and a status that stays pending for the first pendingFor answers, or is failed
// throughout when failed is set.
type fakeBank struct {
	pendingFor int
	failed     bool

	mu        sync.Mutex
	transfers map[string]int64 // key -> amount
	answers   map[string]int   // key -> answers so far
	keys      []string
}

func newFakeBank(t *testing.T, pendingFor int) (*fakeBank, string) {
	t.Helper()
	b := &fakeBank{pendingFor: pendingFor, transfers: map[string]int64{}, answers: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			AccountID   string `json:"account_id"`
			AmountMinor int64  `json:"amount_minor"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		key := r.Header.Get("Idempotency-Key")
		b.mu.Lock()
		defer b.mu.Unlock()
		b.keys = append(b.keys, key)
		w.Header().Set("Content-Type", "application/json")
		prior, seen := b.transfers[key]
		if seen && prior != in.AmountMinor {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"idempotency_conflict","message":"this key was used with a different transfer"}`))
			return
		}
		b.transfers[key] = in.AmountMinor
		b.answers[key]++
		status := "delivered"
		if b.answers[key] <= b.pendingFor {
			status = "pending"
		}
		if b.failed {
			status = "failed"
		}
		code := http.StatusOK
		if !seen {
			code = http.StatusCreated
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "bt-" + key, "status": status})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return b, srv.URL
}

func TestDrizzlectl_FundViaACH_SendsBankTransfer(t *testing.T) {
	e := newEnv(t)
	bank, url := newFakeBank(t, 2)
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	if code := e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if len(bank.transfers) != 1 || bank.transfers["fund:demo-1"] != 10000 {
		t.Errorf("transfers %v, want one of 10000 cents under fund:demo-1", bank.transfers)
	}
	if len(bank.keys) != 3 {
		t.Errorf("%d requests, want 3 (it polls the same key until the webhook is delivered)", len(bank.keys))
	}
	if out := e.out.String(); !strings.Contains(out, "bank_transfer_id bt-fund:demo-1") || !strings.Contains(out, "status delivered") {
		t.Errorf("output %q, want the bank transfer and its delivered status", out)
	}
	if e.dialed != "" {
		t.Errorf("the ledger was dialed (%q): an ACH deposit goes through the bank, not an operator posting", e.dialed)
	}
}

func TestDrizzlectl_FundViaACH_RepeatIsOneTransfer(t *testing.T) {
	e := newEnv(t)
	bank, url := newFakeBank(t, 0)
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	for range 3 {
		if code := e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1"); code != 0 {
			t.Fatalf("exit %d: %s", code, e.err.String())
		}
	}
	if len(bank.transfers) != 1 {
		t.Errorf("%d transfers after three runs with one key, want 1", len(bank.transfers))
	}
}

func TestDrizzlectl_FundViaACH_ReusedKeyWithAnotherAmountFails(t *testing.T) {
	e := newEnv(t)
	_, url := newFakeBank(t, 0)
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1")
	if code := e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "900.00", "--key", "demo-1"); code == 0 || !strings.Contains(e.err.String(), "idempotency_conflict") {
		t.Errorf("exit %d, stderr %q; want the bank's conflict", code, e.err.String())
	}
}

func TestDrizzlectl_FundViaACH_GivesUpWhenTheWebhookIsNeverDelivered(t *testing.T) {
	e := newEnv(t)
	_, url := newFakeBank(t, 1<<30)
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	if code := e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1"); code == 0 || !strings.Contains(e.err.String(), "pending") {
		t.Errorf("exit %d, stderr %q; want a failure that says the transfer is still pending", code, e.err.String())
	}
}

// bank-sim marks a transfer failed when accounts-api refuses its webhook for good; waiting longer cannot help.
func TestDrizzlectl_FundViaACH_StopsAtOnceWhenTheTransferFailed(t *testing.T) {
	e := newEnv(t)
	bank, url := newFakeBank(t, 0)
	bank.failed = true
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	code := e.run("fund", "--via", "ach", "--account", "acct-1", "--amount", "100.00", "--key", "demo-1")
	if code == 0 || !strings.Contains(e.err.String(), "failed") || !strings.Contains(e.err.String(), "bt-fund:demo-1") {
		t.Errorf("exit %d, stderr %q; want a failure naming the transfer and that it failed", code, e.err.String())
	}
	if len(bank.keys) != 1 {
		t.Errorf("%d requests, want 1: a failed transfer is not posted again", len(bank.keys))
	}
	if strings.Contains(e.out.String(), "status delivered") {
		t.Errorf("output %q reports a delivery", e.out.String())
	}
}

func TestDrizzlectl_FundViaACH_RefusesBadInputBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	bank, url := newFakeBank(t, 0)
	e.vars["DRIZZLE_BANK_SIM_URL"] = url
	for _, args := range [][]string{
		{"fund", "--via", "wire", "--account", "a", "--amount", "5", "--key", "k"},                         // unknown path
		{"fund", "--via", "ach", "--account", "a", "--amount", "5", "--key", "k", "--reason", "x"},         // ledger-only flag
		{"fund", "--via", "ach", "--account", "a", "--amount", "5", "--key", "k", "--authorized-by", "me"}, // ledger-only flag
		{"fund", "--via", "ach", "--account", "a", "--amount", "1.005", "--key", "k"},                      // third decimal
	} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v exited %d, want 2 (misuse)", args, code)
		}
	}
	if len(bank.keys) != 0 || e.dialed != "" {
		t.Error("a service was reached for input that must be refused")
	}
}

func TestDrizzlectl_FundViaLedger_StaysTheDefault(t *testing.T) {
	e := newEnv(t)
	if code := e.run("fund", "--via", "ledger", "--account", "acct-1", "--amount", "5.00", "--key", "k"); code != 0 || e.ledger.Postings() != 1 {
		t.Errorf("exit %d with %d postings, want the operator posting", code, e.ledger.Postings())
	}
}

func TestDrizzlectl_Version_PrintsBuildInfo(t *testing.T) {
	e := newEnv(t)
	if code := e.run("version"); code != 0 || !strings.Contains(e.out.String(), runtime.Version()) || !strings.HasPrefix(e.out.String(), "drizzlectl ") {
		t.Errorf("exit %d, output %q; want the program and the Go version this binary was built with", code, e.out.String())
	}
	d := e.deps(&e.out, &e.err)
	d.BuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{GoVersion: "go1.25.4", Main: debug.Module{Version: "v0.7.0"}, Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef0123"}, {Key: "vcs.modified", Value: "true"}}}, true
	}
	e.out.Reset()
	if code := Run(t.Context(), []string{"version"}, d); code != 0 || strings.TrimSpace(e.out.String()) != "drizzlectl v0.7.0 go1.25.4 commit 0123456789ab (modified)" {
		t.Errorf("exit %d, output %q", code, e.out.String())
	}
}

func TestDrizzlectl_Help_ListsOperatorCommands(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	row := regexp.MustCompile("(?m)^\\s*\\| `([^`]+)` \\|")
	for _, m := range row.FindAllStringSubmatch(string(readme), -1) {
		words := []string{}
		for _, w := range strings.Fields(m[1]) {
			if strings.HasPrefix(w, "-") || strings.HasPrefix(w, "[") || strings.HasPrefix(w, "<") || strings.IndexFunc(w, func(r rune) bool { return r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' }) >= 0 {
				break
			}
			words = append(words, w)
		}
		documented = append(documented, strings.Join(words, " "))
	}
	if len(documented) < 15 {
		t.Fatalf("parsed %d commands from the README table, want the whole table", len(documented))
	}

	e := newEnv(t)
	for _, arg := range []string{"help", "--help", "-h"} {
		if code := e.run(arg); code != 0 || e.err.Len() != 0 {
			t.Fatalf("%s exited %d with stderr %q, want 0 and the usage on stdout", arg, code, e.err.String())
		}
		usage := e.out.String()
		for _, c := range documented {
			if !strings.Contains(usage, "\n  "+c+" ") {
				t.Errorf("%s: the usage has no line for %q, which the README documents", arg, c)
			}
		}
		for line := range strings.SplitSeq(strings.SplitN(usage, "environment:", 2)[0], "\n") {
			first, _, _ := strings.Cut(strings.TrimSpace(line), " ")
			if !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") || first == "" {
				continue
			}
			found := false
			for _, c := range documented {
				found = found || strings.HasPrefix(c, first)
			}
			if !found {
				t.Errorf("%s: the usage lists %q but the README table does not", arg, first)
			}
		}
	}
	for _, want := range []string{"DRIZZLE_BANK_SIM_URL", "fund", "--via ach", "version"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("the usage does not mention %q", want)
		}
	}
}

func TestDrizzlectl_Tap_KeyIsSentAsTheIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	for range 2 {
		if code := e.run("tap", "--card", "4000000000000001", "--expiry", "2912", "--amount", "4.50", "--key", "coffee-1"); code != 0 {
			t.Fatalf("exit %d: %s", code, e.err.String())
		}
	}
	for i, c := range e.calls("POST", "/v1/authorizations") {
		if c.idem != "coffee-1" {
			t.Errorf("tap %d sent Idempotency-Key %q, want the --key given", i, c.idem)
		}
	}
}

func TestDrizzlectl_Capture_KeyIsSentAsTheIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	if code := e.run("capture", "--lifecycle", "000000000000001", "--amount", "5.40", "--key", "capture-1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if c := e.calls("POST", "/v1/captures")[0]; c.idem != "capture-1" {
		t.Errorf("Idempotency-Key %q, want the --key given", c.idem)
	}
}

func TestDrizzlectl_CardUpdate_PatchesTheRulesInCents(t *testing.T) {
	e := newEnv(t)
	e.login()
	if code := e.run("card", "update", "--card", "card-1", "--block-mcc", "7995,5813", "--daily-limit", "50.00"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	body := e.calls("PATCH", "/v1/cards/card-1")[0].body
	if mccs, _ := body["blocked_mccs"].([]any); len(mccs) != 2 || mccs[0] != "7995" || mccs[1] != "5813" || body["daily_limit_minor"] != float64(5000) {
		t.Errorf("body %v, want both categories and a 5000 cent daily limit", body)
	}
	for _, args := range [][]string{
		{"card", "update", "--card", "card-1"},                           // nothing to change
		{"card", "update", "--card", "card-1", "--daily-limit", "1.005"}, // third decimal
		{"card", "update", "--card", "card-1", "--block-mcc", "79x5"},    // not a four-digit code
		{"card", "update", "--block-mcc", "7995"},                        // no card
	} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v exited %d, want 2 (misuse)", args, code)
		}
	}
	if n := len(e.calls("PATCH", "/v1/cards/card-1")); n != 1 {
		t.Errorf("%d PATCH calls, want only the valid one", n)
	}
}

func TestDrizzlectl_Status_FlagsAnOverdrawnAccount(t *testing.T) {
	e := newEnv(t)
	e.login()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/transactions") {
			_, _ = w.Write([]byte(`{"holds":[],"transactions":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"posted_minor":0,"held_minor":4000,"available_minor":-4000,"overdrawn":true}`))
	}))
	t.Cleanup(api.Close)
	e.vars["DRIZZLE_ACCOUNTS_URL"] = api.URL
	if code := e.run("status", "--account", "acct-1"); code != 0 || !strings.Contains(e.out.String(), "available -4000") || !strings.Contains(e.out.String(), "overdrawn true") {
		t.Errorf("exit %d, output %q; want the negative available and an overdrawn line", code, e.out.String())
	}
	e.vars["DRIZZLE_ACCOUNTS_URL"] = e.srv.URL
	if e.run("status", "--account", "acct-1"); strings.Contains(e.out.String(), "overdrawn") {
		t.Errorf("output %q mentions overdrawn for an account that is not", e.out.String())
	}
}
