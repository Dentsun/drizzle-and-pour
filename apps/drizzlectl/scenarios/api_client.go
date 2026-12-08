package scenarios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/jsonapi"
)

// APIClient: a client with the sub-accounts scope gets a token and can run sub-accounts, but not issue a card on the
// main account; its secret is in the create reply only (not in a repeat of the create, not in the list); once revoked
// it gets no new token. No step prints the secret or a token.
var APIClient = Scenario{Name: "api-client", NoCard: true, Run: apiClient}

// client is an API client of the customer, with a token for the sub-account routes.
type client struct{ ID, Token string }

type clientCredentials struct {
	ID     string   `json:"id"`
	Status string   `json:"status"`
	Scopes []string `json:"scopes"`
	Secret string   `json:"secret"`
}

func apiClient(ctx context.Context, s Stack, a Account, _ Card) (r Result, err error) {
	key := "scenario:" + uuid.NewString()
	created, _, err := s.createClient(ctx, a, key)
	if err != nil {
		return r, err
	}
	if created.Secret == "" || created.Status != "active" || !slices.Equal(created.Scopes, []string{"sub-accounts"}) {
		return r, fmt.Errorf("created client %s has status %q, scopes %v, secret present %v; want an active client with the sub-accounts scope and a secret",
			created.ID, created.Status, created.Scopes, created.Secret != "")
	}
	token, err := s.clientToken(ctx, created.ID, created.Secret)
	if err != nil {
		return r, err
	}
	cl := client{ID: created.ID, Token: token}
	if _, err := s.createSubaccount(ctx, cl, a, map[string]any{"name": "scenario", "reference": uuid.NewString()}, http.StatusCreated); err != nil {
		return r, err
	}
	if err := wantRefused(s.call(ctx, http.MethodPost, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID)+"/cards", cl.Token, nil, nil), http.StatusForbidden); err != nil {
		return r, fmt.Errorf("issuing a card on the main account with the client's token: %w", err)
	}

	again, raw, err := s.createClient(ctx, a, key)
	if err != nil {
		return r, err
	}
	if leaked := again.Secret != "" || bytes.Contains(raw, []byte(created.Secret)); again.ID != created.ID || leaked {
		return r, fmt.Errorf("the repeat of the create answered client %s with the secret present %v, want client %s without its secret", again.ID, leaked, created.ID)
	}
	if err := s.wantClientListWithout(ctx, a, created.Secret); err != nil {
		return r, err
	}

	var revoked clientCredentials
	if err := s.callWant(ctx, http.StatusOK, http.MethodDelete, s.AccountsURL+"/v1/api-clients/"+url.PathEscape(created.ID), a.Bearer, nil, &revoked); err != nil {
		return r, err
	}
	if revoked.Status != "revoked" || revoked.Secret != "" {
		return r, fmt.Errorf("the revoked client has status %q and secret present %v, want revoked without a secret", revoked.Status, revoked.Secret != "")
	}
	_, err = s.clientToken(ctx, created.ID, created.Secret)
	if err := wantRefused(err, http.StatusUnauthorized); err != nil {
		return r, fmt.Errorf("a token for the revoked client: %w", err)
	}
	return r, s.wantClientListWithout(ctx, a, created.Secret)
}

// createClient creates an API client with the sub-accounts scope under key and returns its reply and the raw body.
func (s Stack) createClient(ctx context.Context, a Account, key string) (clientCredentials, []byte, error) {
	var raw json.RawMessage
	// A repeat under the same key answers 201 too: it replays the create, without the secret.
	err := s.callKeyed(ctx, http.StatusCreated, http.MethodPost, s.AccountsURL+"/v1/api-clients", a.Bearer, key, map[string]any{"name": "scenario", "scopes": []string{"sub-accounts"}}, &raw)
	if err != nil {
		return clientCredentials{}, nil, err
	}
	var c clientCredentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return clientCredentials{}, nil, errors.New("POST /v1/api-clients: the reply is not the expected JSON")
	}
	return c, raw, nil
}

// newClient creates an API client and exchanges its secret for a token. The secret stays in this function.
func (s Stack) newClient(ctx context.Context, a Account) (client, error) {
	c, _, err := s.createClient(ctx, a, "scenario:"+uuid.NewString())
	if err != nil {
		return client{}, err
	}
	token, err := s.clientToken(ctx, c.ID, c.Secret)
	return client{ID: c.ID, Token: token}, err
}

// clientToken exchanges a client's ID and secret for a token (OAuth client credentials, the secret in basic auth). A
// refusal is a *jsonapi.Refusal, which names the route and status only.
func (s Stack) clientToken(ctx context.Context, id, secret string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.AccountsURL+"/v1/oauth/token", strings.NewReader(url.Values{"grant_type": {"client_credentials"}}.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(id, secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	got, err := jsonapi.Do(s.HTTP, req, &tok)
	if err != nil {
		return "", err
	}
	if got != http.StatusOK || tok.AccessToken == "" {
		return "", fmt.Errorf("POST /v1/oauth/token answered HTTP %d with the access token present %v, want 200 and a token", got, tok.AccessToken != "")
	}
	return tok.AccessToken, nil
}

func (s Stack) wantClientListWithout(ctx context.Context, a Account, secret string) error {
	var raw json.RawMessage
	if err := s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/api-clients", a.Bearer, nil, &raw); err != nil {
		return err
	}
	if bytes.Contains(raw, []byte(secret)) {
		return errors.New("the API client list carries the client's secret")
	}
	return nil
}

// refusalCode is the error code of a refusal, or empty for any other error.
func refusalCode(err error) string {
	var refusal *jsonapi.Refusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

// wantRefused checks err is a refusal with HTTP status want.
func wantRefused(err error, want int) error {
	var refusal *jsonapi.Refusal
	switch {
	case err == nil:
		return fmt.Errorf("accepted, want HTTP %d", want)
	case !errors.As(err, &refusal):
		return err
	case refusal.Status != want:
		return fmt.Errorf("%w, want HTTP %d", err, want)
	}
	return nil
}
