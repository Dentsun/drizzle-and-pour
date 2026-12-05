//go:build integration

package server_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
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

// raceSignUp starts n sign-ups with one key and returns their statuses and bodies once all of them are blocked on the
// key's row lock behind the one that is inside the ledger call. The gate decides how that first call ends.
func raceSignUp(t *testing.T, e *env, n int, first codes.Code) (statuses []int, bodies []string) {
	t.Helper()
	entered, release := e.ledger.GateCreateAccount()
	statuses, bodies = make([]int, n), make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], bodies[i], _ = e.do("POST", "/v1/customers", "", "gate-key", credentials("gate@example.com", testPassword))
		}()
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no request reached the ledger")
	}
	deadline := time.Now().Add(15 * time.Second)
	for waiting := 0; waiting < n-1; {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests are waiting on the key's lock, want %d", waiting, n-1)
		}
		if err := e.db.Owner.QueryRow(t.Context(), "select count(*) from pg_stat_activity where wait_event_type = 'Lock'").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	release(first)
	wg.Wait()
	return statuses, bodies
}

func TestCreateCustomer_Concurrent_WaitersReplayTheFirstReply(t *testing.T) {
	e := newEnv(t)
	const n = 6
	statuses, bodies := raceSignUp(t, e, n, codes.OK)
	for i := range n {
		if statuses[i] != http.StatusCreated || bodies[i] != bodies[0] {
			t.Fatalf("request %d: %d %s; want 201 and the same body as request 0 (%s)", i, statuses[i], bodies[i], bodies[0])
		}
	}
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("%d customers, %d accounts, %d ledger accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"), e.ledger.AccountCount())
	}
}

func TestCreateCustomer_Concurrent_FirstRollsBack_AWaiterCompletesTheSignUp(t *testing.T) {
	e := newEnv(t)
	const n = 6
	statuses, bodies := raceSignUp(t, e, n, codes.Unavailable)
	failed, created := 0, 0
	var reply string
	for i := range n {
		switch statuses[i] {
		case http.StatusServiceUnavailable:
			failed++
		case http.StatusCreated:
			created++
			if reply == "" {
				reply = bodies[i]
			}
			if bodies[i] != reply {
				t.Fatalf("201 bodies differ: %s and %s", bodies[i], reply)
			}
		default:
			t.Fatalf("request %d: %d %s", i, statuses[i], bodies[i])
		}
	}
	if failed != 1 || created != n-1 {
		t.Fatalf("statuses %v: want one 503 (the first) and %d 201s", statuses, n-1)
	}
	if e.count(t, "customers") != 1 || e.count(t, "accounts") != 1 || e.ledger.AccountCount() != 1 {
		t.Fatalf("%d customers, %d accounts, %d ledger accounts; want 1 each", e.count(t, "customers"), e.count(t, "accounts"), e.ledger.AccountCount())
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
		"no key":               {"", credentials("a@example.com", testPassword)},
		"bad email":            {"k", credentials("not-an-email", testPassword)},
		"display name":         {"k", credentials("Alice <a@example.com>", testPassword)},
		"short password":       {"k", credentials("a@example.com", "short")},
		"unknown field":        {"k", `{"email":"a@example.com","password":"correct horse battery","admin":true}`},
		"not json":             {"k", "nope"},
		"key with a high byte": {"badÿkey", credentials("a@example.com", testPassword)},
		"key with a space":     {"bad key", credentials("a@example.com", testPassword)},
		"non-ascii email":      {"k", credentials("jürgen@example.com", testPassword)},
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
	if !strings.Contains(body, `"ledger_unavailable"`) || e.count(t, "customers") != 0 || e.count(t, "idempotency_keys") != 0 || e.count(t, "outbox") != 0 {
		t.Fatalf("a failed sign-up must leave nothing locally: %s, %d customers, %d events", body, e.count(t, "customers"), e.count(t, "outbox"))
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
	for _, table := range []string{"customers", "accounts", "idempotency_keys", "outbox"} {
		if n := e.count(t, table); n != 0 {
			t.Errorf("%d rows in %s after a stalled sign-up, want 0", n, table)
		}
	}
}

func TestSignUp_PublishesAccountCreatedOnce(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k-1", "alice@example.com")
	e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", "k-1", credentials("alice@example.com", testPassword)) // a replay
	created := e.eventsOfType(t, "account.created")
	if len(created) != 1 || created[0].Aggregate != "account" || created[0].Key != c.AccountId.String() {
		t.Fatalf("account.created events = %+v, want one keyed by the account ID on the account aggregate", created)
	}
	var ev eventsv1.AccountCreated
	created[0].payload(t, &ev)
	var ledgerID string
	if err := e.db.Owner.QueryRow(t.Context(), "select ledger_account_id::text from accounts where id = $1", c.AccountId).Scan(&ledgerID); err != nil {
		t.Fatal(err)
	}
	if ev.AccountId != c.AccountId.String() || ev.CustomerId != c.CustomerId.String() || ev.LedgerAccountId != ledgerID || ev.Mode != "usd" {
		t.Fatalf("event = %v, want the account, customer and ledger account IDs and mode usd", &ev)
	}
}
