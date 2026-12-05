//go:build integration

package server_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

func TestCreateCustomer_CreatesCustomerAccountAndLedgerAccount(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k-1", "Alice@Example.com")
	if c.Email != "alice@example.com" {
		t.Errorf("email = %q, want it lowercased", c.Email)
	}
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("customers %d, accounts %d, ledger accounts %d; want 1 each", e.count(t, "customers"), e.count(t, "accounts"), e.ledger.AccountCount())
	}
	var ledgerID string
	if err := e.db.Owner.QueryRow(t.Context(), "select ledger_account_id::text from accounts where id = $1", c.AccountId).Scan(&ledgerID); err != nil || ledgerID == "" {
		t.Fatalf("the account row has no ledger account: %q %v", ledgerID, err)
	}
}

func TestCreateCustomer_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, func() (string, error) { return signUpCall(e, "dup-key", "dup@example.com") })
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("a repeated key made %d customers, %d accounts, %d ledger accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"), e.ledger.AccountCount())
	}
}

func TestCreateCustomer_Duplicate_ReplayIsMarked(t *testing.T) {
	e := newEnv(t)
	send := func() string {
		req, err := http.NewRequest("POST", e.url+"/v1/customers", strings.NewReader(credentials("rep@example.com", testPassword)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", "rep-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.Header.Get("Idempotent-Replayed")
	}
	if first, second := send(), send(); first != "" || second != "true" {
		t.Fatalf("Idempotent-Replayed = %q then %q, want absent then true", first, second)
	}
}

func TestCreateCustomer_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2) // a handler needing a second connection inside its transaction deadlocks here
	idempotencytest.Concurrent(t, 8, func() (string, error) { return signUpCall(e, "conc-key", "conc@example.com") })
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("concurrent requests with one key made %d customers, %d accounts, %d ledger accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"), e.ledger.AccountCount())
	}
}

func signUpCall(e *env, key, email string) (string, error) {
	status, body, err := e.do("POST", "/v1/customers", "", key, credentials(email, testPassword))
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("status %d: %s", status, body)
	}
	return body, nil
}

func TestCreateCustomer_SameKeyDifferentBody_Conflict(t *testing.T) {
	e := newEnv(t)
	e.signUp(t, "same-key", "one@example.com")
	body := e.mustDo(t, http.StatusConflict, "POST", "/v1/customers", "", "same-key", credentials("two@example.com", testPassword))
	if !strings.Contains(body, `"idempotency_conflict"`) {
		t.Fatalf("body %s, want reason idempotency_conflict", body)
	}
	e.mustDo(t, http.StatusConflict, "POST", "/v1/customers", "", "same-key", credentials("one@example.com", testPassword+"x"))
	if e.count(t, "customers") != 1 {
		t.Fatalf("%d customers, want 1", e.count(t, "customers"))
	}
}

func TestCreateCustomer_EmailTakenWithDifferentKeys_ExactlyOneWins(t *testing.T) {
	e := newEnvWithPool(t, 2)
	const n = 6
	statuses := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], _, _ = e.do("POST", "/v1/customers", "", fmt.Sprintf("key-%d", i), credentials("race@example.com", testPassword))
		}()
	}
	wg.Wait()
	created, taken := 0, 0
	for _, s := range statuses {
		switch s {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			taken++
		}
	}
	if created != 1 || taken != n-1 {
		t.Fatalf("statuses %v: %d created, %d conflicts; want 1 and %d", statuses, created, taken, n-1)
	}
	if e.count(t, "customers") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("%d customers, %d ledger accounts; want 1 each (a refused sign-up must not reach the ledger)", e.count(t, "customers"), e.ledger.AccountCount())
	}
}

func TestCreateCustomer_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct{ key, body string }{
		"no key":         {"", credentials("a@example.com", testPassword)},
		"bad email":      {"k", credentials("not-an-email", testPassword)},
		"display name":   {"k", credentials("Alice <a@example.com>", testPassword)},
		"short password": {"k", credentials("a@example.com", "short")},
		"unknown field":  {"k", `{"email":"a@example.com","password":"correct horse battery","admin":true}`},
		"not json":       {"k", "nope"},
	} {
		status, body, err := e.do("POST", "/v1/customers", "", tc.key, tc.body)
		if err != nil || status != http.StatusBadRequest || !strings.Contains(body, `"invalid_request"`) {
			t.Errorf("%s: %d %s %v, want 400 invalid_request", name, status, body, err)
		}
	}
	if e.count(t, "customers") != 0 || e.count(t, "idempotency_keys") != 0 {
		t.Fatal("a refused request left rows behind")
	}
}

func TestCreateCustomer_LedgerFailsAfterCreating_RetryUsesTheSameLedgerAccount(t *testing.T) {
	e := newEnv(t)
	e.ledger.FailNextCreateAfterCreating()
	body := e.mustDo(t, http.StatusServiceUnavailable, "POST", "/v1/customers", "", "retry-key", credentials("r@example.com", testPassword))
	if !strings.Contains(body, `"ledger_unavailable"`) || e.count(t, "customers") != 0 || e.count(t, "idempotency_keys") != 0 {
		t.Fatalf("a failed sign-up must leave nothing locally: %s, %d customers", body, e.count(t, "customers"))
	}
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "retry-key", credentials("r@example.com", testPassword))
	if e.ledger.AccountCount() != 1 || e.count(t, "customers") != 1 {
		t.Fatalf("%d ledger accounts, %d customers; the retry must reuse the first attempt's ledger account", e.ledger.AccountCount(), e.count(t, "customers"))
	}
}

func TestCreateCustomer_PasswordNotStoredInClear(t *testing.T) {
	e := newEnv(t)
	e.signUp(t, "k", "p@example.com")
	var hash string
	var fp []byte
	if err := e.db.Owner.QueryRow(t.Context(), "select c.password_hash, i.fingerprint from customers c, idempotency_keys i").Scan(&hash, &fp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") || strings.Contains(hash, testPassword) || strings.Contains(string(fp), testPassword) {
		t.Fatalf("stored hash %q or fingerprint leaks the password", hash)
	}
}

func TestCreateCustomer_LedgerStalls_503WithinTheDeadlineAndNothingKept(t *testing.T) {
	e := newEnv(t)
	e.ledger.BlockCreateAccount()
	started := time.Now()
	body := e.mustDo(t, http.StatusServiceUnavailable, "POST", "/v1/customers", "", "stall-key", credentials("stall@example.com", testPassword))
	if elapsed := time.Since(started); elapsed > 8*time.Second {
		t.Fatalf("took %s: the ledger call has no deadline", elapsed)
	}
	if !strings.Contains(body, `"ledger_unavailable"`) {
		t.Fatalf("body %s, want reason ledger_unavailable", body)
	}
	for _, table := range []string{"customers", "accounts", "idempotency_keys"} {
		if n := e.count(t, table); n != 0 {
			t.Errorf("%d rows in %s after a stalled sign-up, want 0", n, table)
		}
	}
}
