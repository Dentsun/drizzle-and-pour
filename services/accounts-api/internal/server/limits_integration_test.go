//go:build integration

package server_test

import (
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/server"
)

// The httptest peer is always 127.0.0.1, so trusting it lets a test choose the client address with X-Forwarded-For.
var trustLoopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// from sends a sign-up or log-in as if from the client forwardedFor names (no header when empty) and returns the status,
// the body and the Retry-After header.
func (e *env) from(t *testing.T, path, key, forwardedFor, body string) (int, string, string) {
	t.Helper()
	req, err := http.NewRequest("POST", e.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(reply), resp.Header.Get("Retry-After")
}

func signUpFrom(t *testing.T, e *env, i int, forwardedFor string) int {
	t.Helper()
	status, _, _ := e.from(t, "/v1/customers", fmt.Sprintf("key-%d", i), forwardedFor, credentials(fmt.Sprintf("c%d@example.com", i), testPassword))
	return status
}

func TestSignup_UnderLimit_Accepted(t *testing.T) {
	e := newEnvWithEdge(t, server.Edge{IPBurst: 3})
	for i := range 3 {
		if status := signUpFrom(t, e, i, ""); status != http.StatusCreated {
			t.Fatalf("sign-up %d of 3: %d, want 201", i+1, status)
		}
	}
}

func TestSignup_OverPerClientLimit_Refused(t *testing.T) {
	e := newEnvWithEdge(t, server.Edge{IPBurst: 3})
	for i := range 3 {
		signUpFrom(t, e, i, "")
	}
	status, body, retry := e.from(t, "/v1/customers", "key-3", "", credentials("c3@example.com", testPassword))
	if status != http.StatusTooManyRequests || !strings.Contains(body, `"rate_limited"`) || retry == "" {
		t.Fatalf("the fourth sign-up: %d %s, Retry-After %q; want 429 rate_limited with Retry-After", status, body, retry)
	}
	if e.count(t, "customers") != 3 || e.count(t, "idempotency_keys") != 3 || e.ledger.AccountCount() != 3 {
		t.Fatalf("%d customers, %d keys, %d ledger accounts; want 3 each: a refused sign-up stores nothing", e.count(t, "customers"), e.count(t, "idempotency_keys"), e.ledger.AccountCount())
	}
	e.clock.Advance(server.SignUpInterval)
	if status := signUpFrom(t, e, 3, ""); status != http.StatusCreated {
		t.Fatalf("after one interval: %d, want 201", status)
	}
}

func TestSignup_ForwardedForOnlyFromTrustedProxy(t *testing.T) {
	untrusted := newEnvWithEdge(t, server.Edge{IPBurst: 2})
	signUpFrom(t, untrusted, 0, "198.51.100.1")
	signUpFrom(t, untrusted, 1, "198.51.100.2")
	if status := signUpFrom(t, untrusted, 2, "198.51.100.3"); status != http.StatusTooManyRequests {
		t.Fatalf("no trusted proxy, a third forwarded address: %d, want 429: the header is the caller's to write", status)
	}

	trusted := newEnvWithEdge(t, server.Edge{IPBurst: 2, TrustedProxies: trustLoopback})
	signUpFrom(t, trusted, 0, "198.51.100.1")
	signUpFrom(t, trusted, 1, "198.51.100.1")
	if status := signUpFrom(t, trusted, 2, "192.0.2.66, 198.51.100.1"); status != http.StatusTooManyRequests {
		t.Fatalf("a spoofed entry left of the proxy's: %d, want 429, keyed on the address the proxy saw", status)
	}
	if status := signUpFrom(t, trusted, 3, "198.51.100.2"); status != http.StatusCreated {
		t.Fatalf("another client behind the trusted proxy: %d, want 201", status)
	}
}

func TestLogin_UnderLimit_Accepted(t *testing.T) {
	e := newEnvWithEdge(t, server.Edge{IPBurst: 3})
	e.signUp(t, "k", "a@example.com")
	for range 3 {
		e.login(t, "a@example.com")
	}
}

func TestLogin_OverPerClientLimit_Refused(t *testing.T) {
	e := newEnvWithEdge(t, server.Edge{IPBurst: 3})
	e.signUp(t, "k", "a@example.com")
	for i := range 3 {
		e.from(t, "/v1/sessions", "", "", credentials(fmt.Sprintf("other%d@example.com", i), testPassword))
	}
	status, body, retry := e.from(t, "/v1/sessions", "", "", credentials("a@example.com", testPassword))
	if status != http.StatusTooManyRequests || !strings.Contains(body, `"rate_limited"`) || retry == "" {
		t.Fatalf("the fourth log-in from one address: %d %s, Retry-After %q; want 429 rate_limited with Retry-After", status, body, retry)
	}
}

func TestLogin_OverPerEmailLimit_Refused(t *testing.T) {
	e := newEnvWithEdge(t, server.Edge{TrustedProxies: trustLoopback})
	e.signUp(t, "k", "a@example.com")
	for i := range server.EmailBurst {
		if status, _, _ := e.from(t, "/v1/sessions", "", fmt.Sprintf("198.51.100.%d", i+1), credentials("a@example.com", "wrong password")); status != http.StatusUnauthorized {
			t.Fatalf("guess %d: %d, want 401", i+1, status)
		}
	}
	if status, _, _ := e.from(t, "/v1/sessions", "", "203.0.113.1", credentials(" A@Example.com", testPassword)); status != http.StatusTooManyRequests {
		t.Fatalf("the same email, written differently, from a fresh address: %d, want 429", status)
	}
	if status, _, _ := e.from(t, "/v1/sessions", "", "203.0.113.1", credentials("b@example.com", testPassword)); status != http.StatusUnauthorized {
		t.Fatalf("another email from that address: %d, want 401: the address's own bucket is not spent", status)
	}
}
