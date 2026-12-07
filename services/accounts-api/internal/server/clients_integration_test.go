//go:build integration

package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
)

const clientBody = `{"name":"Allowance","scopes":["sub-accounts"]}`

// createClient makes an API client for the customer and returns the reply, which carries the secret.
func (e *env) createClient(t *testing.T, c customer, key, body string) api.ApiClient {
	t.Helper()
	var got api.ApiClient
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusCreated, "POST", "/v1/api-clients", c.Token, key, body)), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// exchange posts to the token endpoint with HTTP Basic credentials and a form body, and returns the status and body.
func (e *env) exchange(t *testing.T, id, secret, form string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.url+"/v1/oauth/token", strings.NewReader(form))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != "" || secret != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(id+":"+secret)))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const grant = "grant_type=client_credentials"

// clientToken exchanges the client's credentials for a bearer token.
func (e *env) clientToken(t *testing.T, cl api.ApiClient) string {
	t.Helper()
	status, body := e.exchange(t, cl.Id.String(), *cl.Secret, grant)
	if status != http.StatusOK {
		t.Fatalf("token exchange: %d %s", status, body)
	}
	var tok api.OauthToken
	if err := json.Unmarshal([]byte(body), &tok); err != nil {
		t.Fatal(err)
	}
	return tok.AccessToken
}

func TestAPIClient_Create_ShowsTheSecretOnceAndStoresOnlyAHash(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	cl := e.createClient(t, c, "k1", clientBody)
	if cl.Secret == nil || len(*cl.Secret) < 32 || cl.Status != api.ApiClientStatusActive || len(cl.Scopes) != 1 || cl.Scopes[0] != "sub-accounts" || cl.Name != "Allowance" {
		t.Fatalf("client = %+v, want an active sub-accounts client with a long secret", cl)
	}
	var plain int
	if err := e.db.Owner.QueryRow(t.Context(), "select count(*) from api_clients where secret_hash = convert_to($1, 'UTF8')", *cl.Secret).Scan(&plain); err != nil || plain != 0 {
		t.Errorf("the secret is stored as itself (%v)", err)
	}
	again := e.createClient(t, c, "k1", clientBody)
	if again.Id != cl.Id || again.Secret != nil {
		t.Errorf("a repeat = %+v, want the same client without the secret", again)
	}
	var list api.ApiClientList
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/api-clients", c.Token, "", "")), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Clients) != 1 || list.Clients[0].Id != cl.Id || list.Clients[0].Secret != nil {
		t.Errorf("list = %+v, want the one client and no secret", list)
	}
}

func clientCall(e *env, c customer, key, body string) func() (string, error) {
	return func() (string, error) {
		status, got, err := e.do("POST", "/v1/api-clients", c.Token, key, body)
		if err != nil || status != http.StatusCreated {
			return "", errStatus(status, got, err)
		}
		var cl api.ApiClient
		if err := json.Unmarshal([]byte(got), &cl); err != nil {
			return "", err
		}
		return cl.Id.String(), nil
	}
}

func TestAPIClient_Create_Duplicate(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.newCustomer(t, "alice")
	idempotencytest.Duplicate(t, clientCall(e, c, "k1", clientBody))
	if n := e.count(t, "api_clients"); n != 1 {
		t.Errorf("%d clients for one key, want 1", n)
	}
}

func TestAPIClient_Create_Concurrent(t *testing.T) {
	e := newEnvWithPool(t, 2)
	c := e.newCustomer(t, "alice")
	idempotencytest.Concurrent(t, 8, clientCall(e, c, "k1", clientBody))
	if n := e.count(t, "api_clients"); n != 1 {
		t.Errorf("%d clients for one key under 8 concurrent calls, want 1", n)
	}
}

func TestAPIClient_Create_SameKeyOtherBody_Conflict(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	e.createClient(t, c, "k1", clientBody)
	e.mustDo(t, http.StatusConflict, "POST", "/v1/api-clients", c.Token, "k1", `{"name":"Other","scopes":["sub-accounts"]}`)
}

func TestAPIClient_Create_RefusesBadRequests(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	for name, body := range map[string]string{
		"no scopes":       `{"name":"x","scopes":[]}`,
		"unknown scope":   `{"name":"x","scopes":["admin"]}`,
		"empty name":      `{"name":"","scopes":["sub-accounts"]}`,
		"long name":       `{"name":"` + strings.Repeat("n", 101) + `","scopes":["sub-accounts"]}`,
		"control in name": `{"name":"a\u0000b","scopes":["sub-accounts"]}`,
		"unknown field":   `{"name":"x","scopes":["sub-accounts"],"extra":1}`,
	} {
		if status, got, _ := e.do("POST", "/v1/api-clients", c.Token, "k-"+strings.ReplaceAll(name, " ", "-"), body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, status, got)
		}
	}
	e.mustDo(t, http.StatusBadRequest, "POST", "/v1/api-clients", c.Token, "", clientBody)
	e.mustDo(t, http.StatusUnauthorized, "POST", "/v1/api-clients", "", "k1", clientBody)
	if n := e.count(t, "api_clients"); n != 0 {
		t.Errorf("%d clients after refusals, want 0", n)
	}
}

func TestApiClient_OldScopeRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	got := e.mustDo(t, http.StatusBadRequest, "POST", "/v1/api-clients", c.Token, "k1", `{"name":"Allowance","scopes":["agents"]}`)
	if !strings.Contains(got, `"reason":"invalid_request"`) {
		t.Errorf("reply %s, want reason invalid_request", got)
	}
	if n := e.count(t, "api_clients"); n != 0 {
		t.Errorf("%d clients after the old scope, want 0", n)
	}
}

func TestOAuthToken_ClientTokenReachesSubaccountRoutesAndNamesTheClient(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	cl := e.createClient(t, c, "k1", clientBody)
	token := e.clientToken(t, cl)

	var me api.Me
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/me", token, "", "")), &me); err != nil {
		t.Fatal(err)
	}
	if me.ClientId == nil || *me.ClientId != cl.Id || me.Scopes == nil || (*me.Scopes)[0] != "sub-accounts" || len(me.AccountIds) != 1 || me.AccountIds[0] != c.AccountID || me.Email != nil {
		t.Errorf("me = %+v, want the client, its scope, the customer's account and no email", me)
	}
	var own api.Me
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/me", c.Token, "", "")), &own); err != nil || own.ClientId != nil || own.Scopes != nil || own.Email == nil || *own.Email != "alice@example.com" {
		t.Errorf("a customer's own me = %+v (%v), want no client and the customer's email", own, err)
	}
	e.mustDo(t, http.StatusOK, "GET", "/v1/accounts/"+c.AccountID.String(), token, "", "")
	var used api.ApiClientList
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/api-clients", c.Token, "", "")), &used); err != nil || used.Clients[0].LastUsedAt == nil {
		t.Errorf("list after a token exchange = %+v (%v), want last_used_at set", used, err)
	}
}

// The sub-accounts scope allows nothing but the sub-account API and reading the account.
func TestOAuthToken_ClientTokenIsRefusedWhereTheRouteIsNotForClients(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	token := e.clientToken(t, e.createClient(t, c, "k1", clientBody))
	acct := "/v1/accounts/" + c.AccountID.String()
	for _, r := range []struct{ method, path, key, body string }{
		{"POST", acct + "/cards", "kc", ""},
		{"GET", acct + "/transactions", "", ""},
		{"GET", "/v1/cards/" + uuid.NewString(), "", ""},
		{"PATCH", "/v1/cards/" + uuid.NewString(), "", `{}`},
		{"POST", "/v1/api-clients", "kn", clientBody},
		{"GET", "/v1/api-clients", "", ""},
		{"DELETE", "/v1/api-clients/" + uuid.NewString(), "", ""},
	} {
		status, got, err := e.do(r.method, r.path, token, r.key, r.body)
		if err != nil || status != http.StatusForbidden || !strings.Contains(got, `"reason":"forbidden"`) {
			t.Errorf("%s %s with a client token: %d %s, want 403 forbidden", r.method, r.path, status, got)
		}
	}
	if e.count(t, "cards") != 0 || e.count(t, "api_clients") != 1 {
		t.Error("a refused call had an effect")
	}
}

func TestOAuthToken_RefusesWhatIsNotAValidExchange(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	cl := e.createClient(t, c, "k1", clientBody)
	id, secret := cl.Id.String(), *cl.Secret
	for name, call := range map[string]func() (int, string){
		"wrong secret":         func() (int, string) { return e.exchange(t, id, secret+"x", grant) },
		"unknown client":       func() (int, string) { return e.exchange(t, uuid.NewString(), secret, grant) },
		"client id not a uuid": func() (int, string) { return e.exchange(t, "nope", secret, grant) },
		"no credentials":       func() (int, string) { return e.exchange(t, "", "", grant) },
	} {
		if status, got := call(); status != http.StatusUnauthorized || !strings.Contains(got, `"reason":"invalid_client"`) {
			t.Errorf("%s: %d %s, want 401 invalid_client", name, status, got)
		}
	}
	for name, form := range map[string]string{"no grant": "", "other grant": "grant_type=password", "query noise": url.Values{"grant_type": {"client_credentials"}, "scope": {"admin"}}.Encode() + "x="} {
		status, got := e.exchange(t, id, secret, form)
		want := http.StatusBadRequest
		if name == "query noise" {
			want = http.StatusOK // an unsupported scope parameter is ignored
		}
		if status != want {
			t.Errorf("%s: %d %s, want %d", name, status, got, want)
		}
	}
}

func TestOAuthToken_ExpiresAfter15Minutes(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	token := e.clientToken(t, e.createClient(t, c, "k1", clientBody))
	e.clock.Advance(15*time.Minute - time.Second)
	e.mustDo(t, http.StatusOK, "GET", "/v1/me", token, "", "")
	e.clock.Advance(time.Second)
	e.mustDo(t, http.StatusUnauthorized, "GET", "/v1/me", token, "", "")
}

func TestAPIClient_Revoke(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer(t, "alice")
	cl := e.createClient(t, c, "k1", clientBody)
	token := e.clientToken(t, cl)
	for range 2 { // repeating changes nothing
		var got api.ApiClient
		if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "DELETE", "/v1/api-clients/"+cl.Id.String(), c.Token, "", "")), &got); err != nil || got.Status != api.ApiClientStatusRevoked || got.Secret != nil {
			t.Fatalf("revoke = %+v (%v), want a revoked client without the secret", got, err)
		}
	}
	if status, got := e.exchange(t, cl.Id.String(), *cl.Secret, grant); status != http.StatusUnauthorized || !strings.Contains(got, "invalid_client") {
		t.Errorf("a token request after revocation: %d %s, want 401 invalid_client", status, got)
	}
	// The token it already holds lives until its expiry (within 15 minutes).
	e.mustDo(t, http.StatusOK, "GET", "/v1/me", token, "", "")
	e.mustDo(t, http.StatusNotFound, "DELETE", "/v1/api-clients/"+uuid.NewString(), c.Token, "", "")
}

func TestAPIClient_OtherCustomersClientIsNotFound(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.newCustomer(t, "alice"), e.newCustomer(t, "bob")
	cl := e.createClient(t, alice, "k1", clientBody)
	e.mustDo(t, http.StatusNotFound, "DELETE", "/v1/api-clients/"+cl.Id.String(), bob.Token, "", "")
	var list api.ApiClientList
	if err := json.Unmarshal([]byte(e.mustDo(t, http.StatusOK, "GET", "/v1/api-clients", bob.Token, "", "")), &list); err != nil || len(list.Clients) != 0 {
		t.Errorf("bob's list = %+v (%v), want empty", list, err)
	}
	// The token decides the customer: alice's client cannot read bob's account.
	token := e.clientToken(t, cl)
	e.mustDo(t, http.StatusNotFound, "GET", "/v1/accounts/"+bob.AccountID.String(), token, "", "")
}

func errStatus(status int, body string, err error) error {
	return fmt.Errorf("status %d %s %v", status, body, err)
}

// The token endpoint is public, so it reads a small form only.
func TestOAuthToken_OversizedForm_400(t *testing.T) {
	e := newEnv(t)
	cl := e.createClient(t, e.newCustomer(t, "alice"), "k1", clientBody)
	status, body := e.exchange(t, cl.Id.String(), *cl.Secret, grant+"&pad="+strings.Repeat("a", 5<<10))
	if status != http.StatusBadRequest || !strings.Contains(body, "invalid_request") {
		t.Errorf("status %d %s, want 400 invalid_request", status, body)
	}
}
