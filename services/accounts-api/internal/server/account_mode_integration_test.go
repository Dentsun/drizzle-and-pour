//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

func accountPath(c customer) string { return "/v1/accounts/" + c.AccountID.String() }

func depositAddressPath(c customer) string { return accountPath(c) + "/deposit-address" }

func modeBody(mode string) string { return `{"mode":"` + mode + `"}` }

// modeIn reads the account's mode as the table holds it.
func (e *env) modeIn(t *testing.T, c customer) string {
	t.Helper()
	var mode string
	if err := e.db.Owner.QueryRow(t.Context(), "select mode from accounts where id = $1", c.AccountID).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return mode
}

func TestPatchAccount_Mode_CustomerOnly(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	e.ledger.Fund(t, alice.Code, 2500)

	var got api.Account
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usdc_visible"))), &got); err != nil {
		t.Fatal(err)
	}
	if got.Id != alice.AccountID || got.Mode != api.UsdcVisible || got.PostedMinor != 2500 || got.AvailableMinor != 2500 {
		t.Fatalf("PATCH replied %+v, want the account in usdc_visible with its balance", got)
	}
	if m := e.modeIn(t, alice); m != "usdc_visible" {
		t.Fatalf("stored mode %q, want usdc_visible", m)
	}

	client := e.clientToken(t, e.createClient(t, alice, "client-1", clientBody))
	status, body, err := e.do("PATCH", accountPath(alice), client, "", modeBody("usd"))
	if err != nil || status != http.StatusForbidden || !strings.Contains(body, `"forbidden"`) {
		t.Fatalf("client token PATCH = %d %s %v, want 403 forbidden", status, body, err)
	}
	if m := e.modeIn(t, alice); m != "usdc_visible" {
		t.Fatalf("a client token changed the mode to %q", m)
	}

	bob := e.newCustomer(t, "bob")
	_, foreign, _ := e.do("PATCH", accountPath(alice), bob.Token, "", modeBody("usd"))
	_, unknown, _ := e.do("PATCH", "/v1/accounts/"+uuid.NewString(), bob.Token, "", modeBody("usd"))
	if foreign != unknown || !strings.Contains(foreign, `"not_found"`) {
		t.Fatalf("another customer's account %q and an unknown one %q must be the same 404", foreign, unknown)
	}
	if m := e.modeIn(t, alice); m != "usdc_visible" {
		t.Fatalf("another customer changed the mode to %q", m)
	}
}

func TestPatchAccount_InvalidMode_422(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	for _, mode := range []string{"usdc", "USD", "", "crypto"} {
		status, body, err := e.do("PATCH", accountPath(alice), alice.Token, "", modeBody(mode))
		if err != nil || status != http.StatusUnprocessableEntity || !strings.Contains(body, `"invalid_mode"`) {
			t.Errorf("mode %q: %d %s %v, want 422 invalid_mode", mode, status, body, err)
		}
	}
	for _, body := range []string{`{"mode":"usd","extra":1}`, `{"mode":`, `{}`} {
		status, reply, err := e.do("PATCH", accountPath(alice), alice.Token, "", body)
		if err != nil || status/100 != 4 || status == http.StatusOK {
			t.Errorf("body %s: %d %s %v, want a 4xx", body, status, reply, err)
		}
	}
	if m := e.modeIn(t, alice); m != "usd" {
		t.Fatalf("a refused PATCH left mode %q, want usd", m)
	}
}

// patchMode sets the mode and names the outcome: the status and the account the reply carries.
func patchMode(e *env, c customer, mode string) func() (string, error) {
	return func() (string, error) {
		status, body, err := e.do("PATCH", accountPath(c), c.Token, "", modeBody(mode))
		if err != nil {
			return "", err
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("PATCH = %d %s", status, body)
		}
		return body, nil
	}
}

func TestPatchAccount_Duplicate_SameMode(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	idempotencytest.Duplicate(t, patchMode(e, alice, "usdc_visible"))
	if m := e.modeIn(t, alice); m != "usdc_visible" {
		t.Fatalf("mode %q, want usdc_visible", m)
	}
}

func TestPatchAccount_Concurrent(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	idempotencytest.Concurrent(t, 8, patchMode(e, alice, "usdc_visible"))
	if m := e.modeIn(t, alice); m != "usdc_visible" {
		t.Fatalf("mode %q, want usdc_visible", m)
	}
}

func TestDepositAddress_USDMode_NotFound(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	status, inUSD, err := e.do("GET", depositAddressPath(alice), alice.Token, "", "")
	if err != nil || status != http.StatusNotFound {
		t.Fatalf("usd mode: %d %s %v, want 404", status, inUSD, err)
	}
	_, unknown, _ := e.do("GET", "/v1/accounts/"+uuid.NewString()+"/deposit-address", alice.Token, "", "")
	if inUSD != unknown || !strings.Contains(inUSD, `"not_found"`) {
		t.Fatalf("usd mode %q must be byte for byte the 404 of an unknown account %q", inUSD, unknown)
	}
	if n := e.treasury.callCount(); n != 0 {
		t.Fatalf("treasury was asked %d times for a usd account, want 0", n)
	}

	// Back from usdc_visible, the address is hidden again.
	e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usdc_visible"))
	e.mustDo(t, http.StatusOK, "GET", depositAddressPath(alice), alice.Token, "", "")
	e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usd"))
	if _, again, _ := e.do("GET", depositAddressPath(alice), alice.Token, "", ""); again != unknown {
		t.Fatalf("back in usd: %q, want the unknown-account 404 %q", again, unknown)
	}
}

func TestDepositAddress_USDCVisible_ReturnsAddress(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usdc_visible"))
	var got api.DepositAddress
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", depositAddressPath(alice), alice.Token, "", "")), &got); err != nil {
		t.Fatal(err)
	}
	if got.Address != fakeDepositAddress {
		t.Fatalf("address %q, want treasury's %q", got.Address, fakeDepositAddress)
	}
	if asked := e.treasury.lastAccount(); asked != alice.AccountID.String() {
		t.Fatalf("treasury was asked for account %q, want %s", asked, alice.AccountID)
	}

	client := e.clientToken(t, e.createClient(t, alice, "client-1", clientBody))
	if status, body, _ := e.do("GET", depositAddressPath(alice), client, "", ""); status != http.StatusForbidden {
		t.Fatalf("client token: %d %s, want 403", status, body)
	}

	bob := e.newCustomer(t, "bob")
	_, foreign, _ := e.do("GET", depositAddressPath(alice), bob.Token, "", "")
	_, unknown, _ := e.do("GET", "/v1/accounts/"+uuid.NewString()+"/deposit-address", bob.Token, "", "")
	if foreign != unknown {
		t.Fatalf("another customer's address %q must be the unknown-account 404 %q", foreign, unknown)
	}
}

func TestDepositAddress_TreasuryUnavailable_503(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usdc_visible"))
	e.treasury.failWith(status.Error(codes.Unavailable, "down"))
	status, body, err := e.do("GET", depositAddressPath(alice), alice.Token, "", "")
	if err != nil || status != http.StatusServiceUnavailable || !strings.Contains(body, `"treasury_unavailable"`) {
		t.Fatalf("treasury down: %d %s %v, want 503 treasury_unavailable", status, body, err)
	}
}

func TestAccountTransactions_USDMode_NamesNoCryptoPosting(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	e.ledger.Fund(t, alice.Code, 1000)
	typeOf := func() string {
		var page api.ActivityPage
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", accountPath(alice)+"/transactions", alice.Token, "", "")), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Transactions) != 1 {
			t.Fatalf("%d transactions, want 1", len(page.Transactions))
		}
		return page.Transactions[0].Type
	}
	if got := typeOf(); got != "deposit" {
		t.Fatalf("usd mode names the deposit %q, want deposit", got)
	}
	e.mustDo(t, http.StatusOK, "PATCH", accountPath(alice), alice.Token, "", modeBody("usdc_visible"))
	if got := typeOf(); got != "deposit_usdc" {
		t.Fatalf("usdc_visible names the deposit %q, want deposit_usdc", got)
	}
}
