package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/auth"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// secretBytes is the size of a client secret before encoding: 256 bits, so a plain SHA-256 is enough to store it.
const secretBytes = 32

func clientBody(c db.ApiClient, secret string) api.ApiClient {
	out := api.ApiClient{Id: c.ID, Name: c.Name, Scopes: c.Scopes, Status: api.ApiClientStatus(c.Status), CreatedAt: c.CreatedAt, LastUsedAt: c.LastUsedAt}
	if secret != "" {
		out.Secret = &secret
	}
	return out
}

func secretHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// GetMe says who the token speaks for.
func (s *Server) GetMe(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	ids, err := db.New(s.pool).ListAccountIDsForCustomer(r.Context(), p.CustomerID)
	if err != nil {
		internalFailure("list accounts", err).write(w)
		return
	}
	me := api.Me{CustomerId: p.CustomerID, AccountIds: ids}
	if p.IsClient() {
		me.ClientId, me.Scopes = &p.ClientID, &p.Scopes
	} else {
		profile, err := db.New(s.pool).GetCustomerProfile(r.Context(), p.CustomerID)
		if err != nil {
			internalFailure("read profile", err).write(w)
			return
		}
		me.Email, me.DisplayName = &profile.Email, profile.DisplayName
	}
	writeValue(w, http.StatusOK, me)
}

// CreateApiClient makes a client. The secret is generated inside the key's transaction and only the reply to this
// request carries it: the stored reply, which a repeat replays, has none.
func (s *Server) CreateApiClient(w http.ResponseWriter, r *http.Request, params api.CreateApiClientParams) {
	if !validIdempotencyKey(params.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	var req api.ApiClientRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	scopes := make([]string, len(req.Scopes))
	for i, sc := range req.Scopes {
		scopes[i] = string(sc)
	}
	scopes = sortedUnique(scopes)
	if !validName(req.Name) || len(scopes) == 0 || slices.ContainsFunc(scopes, func(sc string) bool { return sc != subaccountsScope }) {
		writeError(w, http.StatusBadRequest, "invalid_request", "name must be 1 to 100 characters with no control characters, and scopes must be sub-accounts")
		return
	}
	spec, err := json.Marshal(struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}{req.Name, scopes})
	if err != nil {
		internalFailure("fingerprint client", err).write(w)
		return
	}
	fingerprint := sha256.Sum256(spec)
	s.idempotent(w, r, customerScope(r, uuid.Nil), params.IdempotencyKey, fingerprint[:], func(ctx context.Context, _ pgx.Tx, q *db.Queries) (outcome, *refusal) {
		raw := make([]byte, secretBytes)
		if _, err := rand.Read(raw); err != nil {
			return outcome{}, internalFailure("generate secret", err)
		}
		secret := base64.RawURLEncoding.EncodeToString(raw)
		row, err := q.InsertAPIClient(ctx, db.InsertAPIClientParams{CustomerID: customerFrom(ctx), Name: req.Name, SecretHash: secretHash(secret), Scopes: scopes})
		if err != nil {
			return outcome{}, internalFailure("insert client", err)
		}
		stored, err := json.Marshal(clientBody(row, "")) //nolint:gosec // the secret field is empty here
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		shown, err := json.Marshal(clientBody(row, secret)) //nolint:gosec // the one reply that shows the secret, once
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		return outcome{status: http.StatusCreated, stored: stored, shown: shown}, nil
	})
}

// ListApiClients lists the token's customer's clients, never with a secret.
func (s *Server) ListApiClients(w http.ResponseWriter, r *http.Request) {
	rows, err := db.New(s.pool).ListAPIClients(r.Context(), customerFrom(r.Context()))
	if err != nil {
		internalFailure("list clients", err).write(w)
		return
	}
	out := api.ApiClientList{Clients: make([]api.ApiClient, len(rows))}
	for i, c := range rows {
		out.Clients[i] = clientBody(c, "")
	}
	writeValue(w, http.StatusOK, out)
}

// RevokeApiClient revokes one of the token's customer's clients. Repeating it changes nothing.
func (s *Server) RevokeApiClient(w http.ResponseWriter, r *http.Request, id api.ApiClientId) {
	row, err := db.New(s.pool).RevokeAPIClient(r.Context(), db.RevokeAPIClientParams{ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such client")
		return
	}
	if err != nil {
		internalFailure("revoke client", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, clientBody(row, ""))
}

// maxTokenFormBytes bounds the public token endpoint's form, which is one short grant_type.
const maxTokenFormBytes = 4 << 10

// CreateOauthToken is the client-credentials grant. An unknown client, a wrong secret and a revoked client are one 401,
// reached by the same single statement, so nothing tells them apart.
func (s *Server) CreateOauthToken(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	clientID, err := uuid.Parse(id)
	if !ok || err != nil || secret == "" {
		invalidClient(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenFormBytes)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "client_credentials" {
		writeError(w, http.StatusBadRequest, "invalid_request", "grant_type must be client_credentials, sent as a form")
		return
	}
	now := s.clock.Now()
	row, err := db.New(s.pool).UseAPIClient(r.Context(), db.UseAPIClientParams{ID: clientID, SecretHash: secretHash(secret), Now: &now})
	if errors.Is(err, pgx.ErrNoRows) {
		invalidClient(w)
		return
	}
	if err != nil {
		internalFailure("use client", err).write(w)
		return
	}
	signed, err := s.tokens.IssueClient(row.CustomerID, clientID, row.Scopes)
	if err != nil {
		internalFailure("issue client token", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, api.OauthToken{AccessToken: signed, TokenType: "Bearer", ExpiresIn: int(auth.TokenTTL.Seconds()), Scope: strings.Join(row.Scopes, " ")})
}

func invalidClient(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="drizzle"`)
	writeError(w, http.StatusUnauthorized, "invalid_client", "client ID or secret is wrong")
}
