// Package auth holds accounts-api's token and password code (ADR 0034).
package auth

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

// TokenTTL is how long a customer or client token lives; there is no refresh token.
const TokenTTL = 15 * time.Minute

// ErrInvalidToken is every verification failure: callers answer 401 and never say which check failed.
var ErrInvalidToken = errors.New("auth: invalid token")

// Tokens signs and verifies tokens: HS256 only, with a required expiry.
type Tokens struct {
	key   []byte
	clock clock.Clock
}

// NewTokens returns a Tokens for key. The caller has checked the key's length.
func NewTokens(key []byte, clk clock.Clock) *Tokens { return &Tokens{key: key, clock: clk} }

// Principal is who a verified token speaks for: a customer, or an API client acting for one.
type Principal struct {
	CustomerID uuid.UUID
	// ClientID is the API client of a client token, and uuid.Nil for a customer's own token.
	ClientID uuid.UUID
	Scopes   []string
}

// IsClient reports whether the token was issued to an API client.
func (p Principal) IsClient() bool { return p.ClientID != uuid.Nil }

// HasScope reports whether a client token carries the scope. A customer's token has none and holds no client scope.
func (p Principal) HasScope(scope string) bool {
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// claims adds the OAuth client_id and scope claims to the registered ones (ADR 0051).
type claims struct {
	jwt.RegisteredClaims
	ClientID string `json:"client_id,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// Issue signs a customer token whose subject is the customer, valid for TokenTTL from now.
func (t *Tokens) Issue(customerID uuid.UUID) (string, error) {
	return t.sign(customerID, uuid.Nil, nil)
}

// IssueClient signs a client token: the subject is the customer who owns the client, with the client and its scopes.
func (t *Tokens) IssueClient(customerID, clientID uuid.UUID, scopes []string) (string, error) {
	return t.sign(customerID, clientID, scopes)
}

func (t *Tokens) sign(customerID, clientID uuid.UUID, scopes []string) (string, error) {
	now := t.clock.Now()
	c := claims{RegisteredClaims: jwt.RegisteredClaims{Subject: customerID.String(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(TokenTTL))}}
	if clientID != uuid.Nil {
		c.ClientID, c.Scope = clientID.String(), strings.Join(scopes, " ")
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(t.key)
	if err != nil {
		return "", fmt.Errorf("auth: sign: %w", err)
	}
	return signed, nil
}

// Verify returns who a token speaks for. A token is invalid at exactly its expiry.
func (t *Tokens) Verify(raw string) (Principal, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) { return t.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithTimeFunc(t.clock.Now))
	if err != nil {
		return Principal{}, ErrInvalidToken
	}
	customer, err := uuid.Parse(c.Subject)
	if err != nil {
		return Principal{}, ErrInvalidToken
	}
	p := Principal{CustomerID: customer}
	if c.ClientID == "" {
		if c.Scope != "" { // a customer's token carries no scope
			return Principal{}, ErrInvalidToken
		}
		return p, nil
	}
	if p.ClientID, err = uuid.Parse(c.ClientID); err != nil || p.ClientID == uuid.Nil {
		return Principal{}, ErrInvalidToken
	}
	if p.Scopes = strings.Fields(c.Scope); len(p.Scopes) == 0 {
		return Principal{}, ErrInvalidToken
	}
	return p, nil
}
