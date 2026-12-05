//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/auth"
)

func TestSessions_WrongPasswordRefused(t *testing.T) {
	e := newEnv(t)
	e.signUp(t, "k", "s@example.com")
	_, wrong, _ := e.do("POST", "/v1/sessions", "", "", credentials("s@example.com", "wrong password"))
	status, unknown, _ := e.do("POST", "/v1/sessions", "", "", credentials("nobody@example.com", testPassword))
	if status != http.StatusUnauthorized || wrong != unknown || !strings.Contains(wrong, `"invalid_credentials"`) {
		t.Fatalf("wrong password %q and unknown email %q must both be the same 401", wrong, unknown)
	}
	e.mustDo(t, http.StatusUnauthorized, "POST", "/v1/sessions", "", "", credentials("s@example.com", "wrong password"))
}

func TestSessions_OverlongPasswordRefusedLikeAWrongOne(t *testing.T) {
	e := newEnv(t)
	e.signUp(t, "k", "long@example.com")
	_, wrong, _ := e.do("POST", "/v1/sessions", "", "", credentials("long@example.com", "wrong password"))
	status, long, _ := e.do("POST", "/v1/sessions", "", "", credentials("long@example.com", strings.Repeat("x", 1<<16)))
	if status != http.StatusUnauthorized || long != wrong {
		t.Fatalf("overlong password: %d %q, want the same 401 as a wrong password %q", status, long, wrong)
	}
}

func TestSessions_TokenWorksThenExpiresAfter15Minutes(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k", "t@example.com")
	var session api.Session
	reply := e.mustDo(t, http.StatusOK, "POST", "/v1/sessions", "", "", credentials("t@example.com", testPassword))
	if err := json.Unmarshal([]byte(reply), &session); err != nil || session.TokenType != "Bearer" || session.ExpiresIn != 900 {
		t.Fatalf("session %+v, %v; want a Bearer credential valid for 900 seconds", session, err)
	}
	path := "/v1/accounts/" + c.AccountId.String()
	e.mustDo(t, http.StatusOK, "GET", path, session.AccessToken, "", "")
	e.clock.Advance(auth.TokenTTL)
	e.mustDo(t, http.StatusUnauthorized, "GET", path, session.AccessToken, "", "")
}

func TestAccountRead_ReturnsTheLedgerBalance(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k", "bal@example.com")
	bearer := e.login(t, "bal@example.com")
	code := "customer:" + c.AccountId.String()
	e.ledger.Fund(t, code, 5000)
	e.ledger.Hold(t, code, "L1", 1200)

	var a api.Account
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/accounts/"+c.AccountId.String(), bearer, "", "")), &a); err != nil {
		t.Fatal(err)
	}
	if a.PostedMinor != 5000 || a.HeldMinor != 1200 || a.AvailableMinor != 3800 || a.Currency != "USD" || a.CustomerId != c.CustomerId {
		t.Fatalf("account %+v, want posted 5000, held 1200, available 3800 in USD", a)
	}
}

func TestAccountRead_OtherCustomerForbidden(t *testing.T) {
	e := newEnv(t)
	alice := e.signUp(t, "ka", "alice@example.com")
	e.signUp(t, "kb", "bob@example.com")
	bob := e.login(t, "bob@example.com")

	status, foreign, _ := e.do("GET", "/v1/accounts/"+alice.AccountId.String(), bob, "", "")
	_, unknown, _ := e.do("GET", "/v1/accounts/"+uuid.NewString(), bob, "", "")
	if status != http.StatusNotFound || foreign != unknown {
		t.Fatalf("another customer's account answered %d %s, an unknown one %s; they must be the same 404", status, foreign, unknown)
	}
	_, foreignTx, _ := e.do("GET", "/v1/accounts/"+alice.AccountId.String()+"/transactions", bob, "", "")
	if !strings.Contains(foreignTx, `"not_found"`) {
		t.Fatalf("another customer's transactions answered %s, want not_found", foreignTx)
	}
}

func TestAccountRead_RefusesMissingAndMalformedCredentials(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k", "x@example.com")
	path := "/v1/accounts/" + c.AccountId.String()
	e.mustDo(t, http.StatusUnauthorized, "GET", path, "", "", "")
	e.mustDo(t, http.StatusUnauthorized, "GET", path, "garbage", "", "")
	e.mustDo(t, http.StatusBadRequest, "GET", "/v1/accounts/not-a-uuid", e.login(t, "x@example.com"), "", "")
}

func TestAccountTransactions_NewestFirstWithActiveHoldsOnFirstPage(t *testing.T) {
	e := newEnv(t)
	alice := e.signUp(t, "ka", "alice@example.com")
	bob := e.signUp(t, "kb", "bob@example.com")
	bearer := e.login(t, "alice@example.com")
	code := "customer:" + alice.AccountId.String()
	e.ledger.Hold(t, code, "L1", 700)
	e.ledger.Fund(t, "customer:"+bob.AccountId.String(), 999)
	var funded []string
	for i := range 3 {
		funded = append(funded, e.ledger.Fund(t, code, int64(100*(i+1))).Id)
		time.Sleep(2 * time.Millisecond) // uuidv7 orders by millisecond
	}

	read := func(query string) api.ActivityPage {
		var p api.ActivityPage
		path := "/v1/accounts/" + alice.AccountId.String() + "/transactions" + query
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", path, bearer, "", "")), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := read("?limit=2")
	if len(first.Holds) != 1 || first.Holds[0].HeldMinor != 700 || len(first.Transactions) != 2 || first.NextCursor == nil {
		t.Fatalf("first page %+v, want one hold, two transactions and a cursor", first)
	}
	if got, want := first.Transactions[0].Id.String(), funded[2]; got != want || first.Transactions[0].AmountMinor != 300 {
		t.Fatalf("newest transaction %s amount %d, want %s amount 300", got, first.Transactions[0].AmountMinor, want)
	}
	second := read("?limit=2&cursor=" + *first.NextCursor)
	if len(second.Holds) != 0 || len(second.Transactions) != 1 || second.Transactions[0].Id.String() != funded[0] || second.NextCursor != nil {
		t.Fatalf("second page %+v, want only the oldest transaction, no holds, no cursor", second)
	}
}

func TestAccountTransactions_RefusesBadLimitAndCursor(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k", "x@example.com")
	bearer := e.login(t, "x@example.com")
	for _, q := range []string{"?limit=0", "?limit=201", "?cursor=nope", "?limit=abc"} {
		e.mustDo(t, http.StatusBadRequest, "GET", fmt.Sprintf("/v1/accounts/%s/transactions%s", c.AccountId, q), bearer, "", "")
	}
}

func TestAccountReads_LedgerFailures(t *testing.T) {
	e := newEnv(t)
	c := e.signUp(t, "k", "lf@example.com")
	bearer := e.login(t, "lf@example.com")
	for _, path := range []string{"/v1/accounts/" + c.AccountId.String(), "/v1/accounts/" + c.AccountId.String() + "/transactions"} {
		e.ledger.FailReads(codes.Unavailable)
		if body := e.mustDo(t, http.StatusServiceUnavailable, "GET", path, bearer, "", ""); !strings.Contains(body, `"ledger_unavailable"`) {
			t.Errorf("%s with the ledger unavailable: %s, want ledger_unavailable", path, body)
		}
		e.ledger.FailReads(codes.InvalidArgument)
		if body := e.mustDo(t, http.StatusInternalServerError, "GET", path, bearer, "", ""); !strings.Contains(body, `"internal_error"`) {
			t.Errorf("%s with a non-transient ledger error: %s, want internal_error", path, body)
		}
	}
}
