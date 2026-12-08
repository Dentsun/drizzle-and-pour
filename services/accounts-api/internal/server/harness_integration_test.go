//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/accountstest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/server"
)

func TestMain(m *testing.M) { os.Exit(accountstest.Main(m)) }

const testPassword = "correct horse battery"

// testPANKey is the card number HMAC key the test server runs with.
var testPANKey = bytes.Repeat([]byte("p"), 32)

// env is one migrated database, a fake ledger and a fake treasury behind the real handler on a real listener.
type env struct {
	db       *accountstest.DB
	ledger   *accountstest.FakeLedger
	treasury *fakeTreasury
	clock    *clock.Fake
	srv      *server.Server
	url      string
}

const fakeDepositAddress = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"

// fakeTreasury answers GetDepositAddress with one fixed address and records who asked.
type fakeTreasury struct {
	mu      sync.Mutex
	calls   int
	asked   string
	failure error
}

func (f *fakeTreasury) GetDepositAddress(_ context.Context, in *treasuryv1.GetDepositAddressRequest, _ ...grpc.CallOption) (*treasuryv1.GetDepositAddressResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.asked = in.GetAccountId()
	if f.failure != nil {
		return nil, f.failure
	}
	return &treasuryv1.GetDepositAddressResponse{AccountId: in.GetAccountId(), Address: fakeDepositAddress, LedgerAccountCode: "customer:" + in.GetAccountId()}, nil
}

func (f *fakeTreasury) callCount() int      { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }
func (f *fakeTreasury) lastAccount() string { f.mu.Lock(); defer f.mu.Unlock(); return f.asked }
func (f *fakeTreasury) failWith(err error)  { f.mu.Lock(); defer f.mu.Unlock(); f.failure = err }

func newEnv(t *testing.T) *env { return newEnvWithPool(t, 16) }

// newEnvWithPool limits the service's connections: a handler that takes a second one inside its transaction
// deadlocks when concurrent requests use them all.
func newEnvWithPool(t *testing.T, conns int32) *env { return newEnvWith(t, conns, server.Edge{}) }

// newEnvWithEdge sets the sign-up and log-in limits.
func newEnvWithEdge(t *testing.T, edge server.Edge) *env { return newEnvWith(t, 16, edge) }

func newEnvWith(t *testing.T, conns int32, edge server.Edge) *env {
	t.Helper()
	db := accountstest.New(t)
	fake, client := accountstest.StartFakeLedger(t)
	clk := clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	treasury := &fakeTreasury{}
	srv, err := server.New(db.AppPool(conns), client, treasury, bytes.Repeat([]byte("k"), 32), testPANKey, []byte(testWebhookSecret), clk, edge)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler(func(context.Context) error { return nil }))
	t.Cleanup(ts.Close)
	return &env{db: db, ledger: fake, treasury: treasury, clock: clk, srv: srv, url: ts.URL}
}

// do sends one request and returns the status and body. bearer and key are omitted when empty.
func (e *env) do(method, path, bearer, key, body string) (int, string, error) {
	status, reply, _, err := e.doHeader(method, path, bearer, key, body)
	return status, reply, err
}

func (e *env) doHeader(method, path, bearer, key, body string) (int, string, http.Header, error) {
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		return 0, "", nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header, err
}

func credentials(email, password string) string {
	b, _ := json.Marshal(api.Credentials{Email: email, Password: password}) //nolint:gosec // a test request body
	return string(b)
}

func (e *env) mustDo(t *testing.T, want int, method, path, bearer, key, body string) string {
	t.Helper()
	status, reply, err := e.do(method, path, bearer, key, body)
	if err != nil {
		t.Fatal(err)
	}
	if status != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, status, reply, want)
	}
	return reply
}

func (e *env) signUp(t *testing.T, key, email string) api.Customer {
	t.Helper()
	var c api.Customer
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", "/v1/customers", "", key, credentials(email, testPassword))), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// login returns a signed-in customer's bearer credential.
func (e *env) login(t *testing.T, email string) string {
	t.Helper()
	var s api.Session
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "POST", "/v1/sessions", "", "", credentials(email, testPassword))), &s); err != nil {
		t.Fatal(err)
	}
	return s.AccessToken
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(t.Context(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
