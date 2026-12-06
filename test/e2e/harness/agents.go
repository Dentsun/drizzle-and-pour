package harness

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// APIClient is an API client of a customer, with a token for the agent routes.
type APIClient struct {
	ID    string
	Token string
}

// ClientCredentials is an API client as the API shows it; Secret is set only in the reply that created it.
type ClientCredentials struct {
	ID     string   `json:"id"`
	Status string   `json:"status"`
	Scopes []string `json:"scopes"`
	Secret string   `json:"secret"`
}

// Agent is an agent as the API shows it; Balance is set on a read.
type Agent struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Allocation struct {
		Status string `json:"status"`
	} `json:"allocation"`
	Balance Balance `json:"balance"`
}

// AgentWithCard is the reply that creates an agent; the card number is in it only once.
type AgentWithCard struct {
	Agent Agent `json:"agent"`
	Card  Card  `json:"card"`
}

// Activity is an agent sub-account's page of active holds and posted transactions.
type Activity struct {
	Holds        []Hold `json:"holds"`
	Transactions []struct {
		Type        string `json:"type"`
		AmountMinor int64  `json:"amount_minor"`
	} `json:"transactions"`
}

// CreateAPIClient creates an API client for the customer under an Idempotency-Key (a new one when key is empty) and
// returns its reply and the raw body.
func (s *Stack) CreateAPIClient(t testing.TB, c Customer, key string) (ClientCredentials, []byte) {
	t.Helper()
	var created ClientCredentials
	raw := callKeyed(t, 2*time.Minute, http.MethodPost, s.AccountsURL+"/v1/api-clients", c.session, key, map[string]any{"name": "e2e", "scopes": []string{"agents"}}, http.StatusCreated, &created)
	return created, raw
}

// ListAPIClients reads the customer's API clients and returns the raw body.
func (s *Stack) ListAPIClients(t testing.TB, c Customer) []byte {
	t.Helper()
	return callKeyed(t, 2*time.Minute, http.MethodGet, s.AccountsURL+"/v1/api-clients", c.session, "", nil, http.StatusOK, nil)
}

// RevokeAPIClient revokes the client as its customer.
func (s *Stack) RevokeAPIClient(t testing.TB, c Customer, clientID string) ClientCredentials {
	t.Helper()
	var cl ClientCredentials
	call(t, http.MethodDelete, s.AccountsURL+"/v1/api-clients/"+clientID, c.session, nil, http.StatusOK, &cl)
	return cl
}

// ClientToken exchanges the client ID and secret for a token and expects HTTP status want; the token is empty unless it is 200.
func (s *Stack) ClientToken(t testing.TB, id, secret string, want int) string {
	t.Helper()
	form := url.Values{"grant_type": {"client_credentials"}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.AccountsURL+"/v1/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(id, secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("token exchange: status %d, want %d: %s", resp.StatusCode, want, body)
	}
	if want != http.StatusOK {
		return ""
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" {
		t.Fatalf("token exchange: no access token in %s", body)
	}
	return tok.AccessToken
}

// NewAPIClient creates an API client for the customer and exchanges its secret for a token.
func (s *Stack) NewAPIClient(t testing.TB, c Customer) APIClient {
	t.Helper()
	created, _ := s.CreateAPIClient(t, c, "")
	return APIClient{ID: created.ID, Token: s.ClientToken(t, created.ID, created.Secret, http.StatusOK)}
}

// CreateAgent creates an agent on the customer's account as the API client.
func (s *Stack) CreateAgent(t testing.TB, cl APIClient, c Customer, body map[string]any) AgentWithCard {
	t.Helper()
	a := s.CreateAgentWant(t, cl, c, body, http.StatusCreated)
	if a.Card.Number == "" {
		t.Fatal("the creating reply carried no card number")
	}
	return a
}

// CreateAgentWant is CreateAgent for any expected status; a repeat of a finished create is 200 and carries no card number.
func (s *Stack) CreateAgentWant(t testing.TB, cl APIClient, c Customer, body map[string]any, want int) AgentWithCard {
	t.Helper()
	var a AgentWithCard
	call(t, http.MethodPost, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/agents", cl.Token, body, want, &a)
	return a
}

// ListAgents lists the account's agents as the API client.
func (s *Stack) ListAgents(t testing.TB, cl APIClient, c Customer) []Agent {
	t.Helper()
	var page struct {
		Agents []Agent `json:"agents"`
	}
	call(t, http.MethodGet, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/agents", cl.Token, nil, http.StatusOK, &page)
	return page.Agents
}

// AgentActivity lists the agent sub-account's active holds and posted transactions as the API client.
func (s *Stack) AgentActivity(t testing.TB, cl APIClient, agentID string) Activity {
	t.Helper()
	var a Activity
	call(t, http.MethodGet, s.AccountsURL+"/v1/agents/"+agentID+"/transactions", cl.Token, nil, http.StatusOK, &a)
	return a
}

// PatchAgent changes an agent's status or rules as the API client.
func (s *Stack) PatchAgent(t testing.TB, cl APIClient, agentID string, patch map[string]any) {
	t.Helper()
	call(t, http.MethodPatch, s.AccountsURL+"/v1/agents/"+agentID, cl.Token, patch, http.StatusOK, nil)
}

// AllocateToAgent moves amountMinor from the account's main balance to the agent as the API client.
func (s *Stack) AllocateToAgent(t testing.TB, cl APIClient, agentID string, amountMinor int64) {
	t.Helper()
	s.AllocateToAgentWant(t, cl, agentID, amountMinor, http.StatusCreated)
}

// AllocateToAgentWant is AllocateToAgent for any expected status, such as 422 when the main balance cannot cover it.
func (s *Stack) AllocateToAgentWant(t testing.TB, cl APIClient, agentID string, amountMinor int64, want int) {
	t.Helper()
	call(t, http.MethodPost, s.AccountsURL+"/v1/agents/"+agentID+"/allocations", cl.Token, map[string]any{"amount_minor": amountMinor}, want, nil)
}

// GetAgent reads an agent with its balance as the API client.
func (s *Stack) GetAgent(t testing.TB, cl APIClient, agentID string) Agent {
	t.Helper()
	var a Agent
	call(t, http.MethodGet, s.AccountsURL+"/v1/agents/"+agentID, cl.Token, nil, http.StatusOK, &a)
	return a
}

// AcquirerAuthorization is the acquirer API's reply to an authorization.
type AcquirerAuthorization struct {
	Approved     bool   `json:"approved"`
	ResponseCode string `json:"response_code"`
	ApprovalCode string `json:"approval_code"`
	LifecycleID  string `json:"lifecycle_id"`
}

// PaymentToken swaps the card for a one-time token bound to the merchant, session, maximum and currency.
func (s *Stack) PaymentToken(t testing.TB, card Card, merchantID, session string, maxMinor int64) string {
	t.Helper()
	body := map[string]any{
		"card": map[string]string{"number": card.Number, "expiry": card.Expiry},
		"allowance": map[string]any{
			"merchant_id": merchantID, "checkout_session_id": session, "max_amount_minor": maxMinor, "currency": "USD",
			"expires_at": time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	var tok struct {
		Token string `json:"token"`
	}
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/acquirer/payment_tokens", "", body, http.StatusCreated, &tok)
	return tok.Token
}

// AcquirerAuthorize authorizes a payment as the merchant that owns the API key; want is the expected HTTP status.
func (s *Stack) AcquirerAuthorize(t testing.TB, merchantID, token, session string, amountMinor int64, want int) AcquirerAuthorization {
	t.Helper()
	var a AcquirerAuthorization
	body := map[string]any{"token": token, "merchant_id": merchantID, "checkout_session_id": session, "amount_minor": amountMinor, "currency": "USD"}
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/acquirer/authorizations", s.MerchantKey, body, want, &a)
	return a
}

// NewSession returns a fresh checkout session ID.
func NewSession() string { return "cs_" + uuid.NewString() }

// AcquirerReverse reverses an authorization as the merchant that owns the API key and returns the response code.
func (s *Stack) AcquirerReverse(t testing.TB, lifecycleID string) string {
	t.Helper()
	var r struct {
		ResponseCode string `json:"response_code"`
	}
	call(t, http.MethodPost, s.NetworkSimURL+"/v1/acquirer/reversals", s.MerchantKey, map[string]any{"lifecycle_id": lifecycleID}, http.StatusOK, &r)
	return r.ResponseCode
}

// IssueCardAs asks to issue a card on the customer's main account with the API client's token and expects HTTP status want.
func (s *Stack) IssueCardAs(t testing.TB, cl APIClient, c Customer, want int) {
	t.Helper()
	call(t, http.MethodPost, s.AccountsURL+"/v1/accounts/"+c.AccountID+"/cards", cl.Token, nil, want, nil)
}
