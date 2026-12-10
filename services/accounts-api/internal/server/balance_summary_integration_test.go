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

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

func summaryPath(c customer) string {
	return "/v1/accounts/" + c.AccountID.String() + "/balance-summary"
}

func (e *env) summary(t *testing.T, c customer) api.BalanceSummary {
	t.Helper()
	var s api.BalanceSummary
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", summaryPath(c), c.Token, "", "")), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBalanceSummary_MainAndThreeSubaccounts(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "sum", 10_000)
	var subs []string
	for i := range 3 {
		a := e.createSubaccount(t, http.StatusCreated, c, fmt.Sprintf(`{"name":"Sub %d","reference":"ref-%d","opening_allocation_minor":%d}`, i, i, 1000*(i+1)))
		subs = append(subs, subCode(c, a.Subaccount))
	}
	for i, code := range append([]string{c.Code}, subs...) {
		e.ledger.Hold(t, code, fmt.Sprintf("L%d", i), int64(100*(i+1)))
	}

	got := e.summary(t, c)
	// Main keeps 4000 of 10000 and holds 100; the subs hold 1000, 2000 and 3000 with holds of 200, 300 and 400.
	want := api.BalanceSummary{Currency: "USD", AvailableMinor: 3900, TotalMinor: 10_000, PendingMinor: 1000, SubaccountCount: 3}
	if got != want {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
}

func TestBalanceSummary_NoSubaccounts(t *testing.T) {
	e := newEnv(t)
	c := e.funded(t, "solo", 2500)
	e.ledger.Hold(t, c.Code, "L1", 500)
	want := api.BalanceSummary{Currency: "USD", AvailableMinor: 2000, TotalMinor: 2500, PendingMinor: 500, SubaccountCount: 0}
	if got := e.summary(t, c); got != want {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
}

func TestBalanceSummary_OtherCustomersAccountIsNotFound(t *testing.T) {
	e := newEnv(t)
	alice := e.funded(t, "alice", 100)
	bob := e.newCustomer(t, "bob")
	status, foreign, err := e.do("GET", summaryPath(alice), bob.Token, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, unknown, _ := e.do("GET", "/v1/accounts/"+uuid.NewString()+"/balance-summary", bob.Token, "", "")
	if status != http.StatusNotFound || foreign != unknown {
		t.Fatalf("another customer's summary answered %d %s, an unknown account %s; they must be the same 404", status, foreign, unknown)
	}
}

func TestBalanceSummary_CustomerTokenOnly(t *testing.T) {
	e := newEnv(t)
	alice := e.newCustomer(t, "alice")
	client := e.clientToken(t, e.createClient(t, alice, "client-1", clientBody))
	e.mustDo(t, http.StatusForbidden, "GET", summaryPath(alice), client, "", "")
	e.mustDo(t, http.StatusUnauthorized, "GET", summaryPath(alice), "", "", "")
}

func TestBalanceSummary_LedgerFailures(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "lf")
	e.ledger.FailReads(codes.Unavailable)
	if body := e.mustDo(t, http.StatusServiceUnavailable, "GET", summaryPath(c), c.Token, "", ""); !strings.Contains(body, `"ledger_unavailable"`) {
		t.Errorf("with the ledger unavailable: %s, want ledger_unavailable", body)
	}
	e.ledger.FailReads(codes.InvalidArgument)
	if body := e.mustDo(t, http.StatusInternalServerError, "GET", summaryPath(c), c.Token, "", ""); !strings.Contains(body, `"internal_error"`) {
		t.Errorf("with a non-transient ledger error: %s, want internal_error", body)
	}
}
