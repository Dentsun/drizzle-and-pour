// Package auth holds accounts-api's token and password code (ADR 0034).
package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

// TokenTTL is how long a customer token lives; there is no refresh token.
const TokenTTL = 15 * time.Minute

// ErrInvalidToken is every verification failure: callers answer 401 and never say which check failed.
var ErrInvalidToken = errors.New("auth: invalid token")

// Tokens signs and verifies customer tokens: HS256 only, with a required expiry.
type Tokens struct {
	key   []byte
	clock clock.Clock
}

// NewTokens returns a Tokens for key. The caller has checked the key's length.
func NewTokens(key []byte, clk clock.Clock) *Tokens { return &Tokens{key: key, clock: clk} }

// Issue signs a token whose subject is the customer, valid for TokenTTL from now.
func (t *Tokens) Issue(customerID uuid.UUID) (string, error) {
	now := t.clock.Now()
	claims := jwt.RegisteredClaims{Subject: customerID.String(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(TokenTTL))}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(t.key)
	if err != nil {
		return "", fmt.Errorf("auth: sign: %w", err)
	}
	return signed, nil
}

// Verify returns the customer a token names. A token is invalid at exactly its expiry.
func (t *Tokens) Verify(raw string) (uuid.UUID, error) {
	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return t.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithTimeFunc(t.clock.Now))
	if err != nil {
		return uuid.Nil, ErrInvalidToken
	}
	id, err := uuid.Parse(claims.Subject)
	if err != nil {
		return uuid.Nil, ErrInvalidToken
	}
	return id, nil
}
