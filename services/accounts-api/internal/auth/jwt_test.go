package auth

import (
	"bytes"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

var testKey = bytes.Repeat([]byte("k"), 32)

func newTokens() (*Tokens, *clock.Fake) {
	clk := clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	return NewTokens(testKey, clk), clk
}

func TestJWT_RoundTrip(t *testing.T) {
	tk, _ := newTokens()
	id := uuid.New()
	signed, err := tk.Issue(id)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tk.Verify(signed); err != nil || got.CustomerID != id || got.IsClient() {
		t.Fatalf("verify = %v, %v; want %v", got, err, id)
	}
}

func TestJWT_RejectsNonHS256(t *testing.T) {
	tk, clk := newTokens()
	claims := jwt.RegisteredClaims{Subject: uuid.NewString(), ExpiresAt: jwt.NewNumericDate(clk.Now().Add(time.Minute))}
	forged := map[string]*jwt.Token{
		"HS512": jwt.NewWithClaims(jwt.SigningMethodHS512, claims),
		"none":  jwt.NewWithClaims(jwt.SigningMethodNone, claims),
	}
	for name, tok := range forged {
		key := any(testKey)
		if name == "none" {
			key = jwt.UnsafeAllowNoneSignatureType
		}
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tk.Verify(signed); err == nil {
			t.Errorf("a %s token was accepted", name)
		}
	}
}

func TestJWT_Expires15Minutes(t *testing.T) {
	tk, clk := newTokens()
	signed, err := tk.Issue(uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(TokenTTL - time.Second)
	if _, err := tk.Verify(signed); err != nil {
		t.Fatalf("one second before expiry: %v", err)
	}
	clk.Advance(time.Second)
	if _, err := tk.Verify(signed); err == nil {
		t.Fatal("a token was accepted at exactly its expiry")
	}
}

func TestJWT_RejectsWrongKeyMissingExpiryAndBadSubject(t *testing.T) {
	tk, clk := newTokens()
	other := NewTokens(bytes.Repeat([]byte("x"), 32), clk)
	foreign, _ := other.Issue(uuid.New())
	if _, err := tk.Verify(foreign); err == nil {
		t.Error("a token signed with another key was accepted")
	}
	for name, claims := range map[string]jwt.RegisteredClaims{
		"no expiry":   {Subject: uuid.NewString()},
		"bad subject": {Subject: "not-a-uuid", ExpiresAt: jwt.NewNumericDate(clk.Now().Add(time.Minute))},
	} {
		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tk.Verify(signed); err == nil {
			t.Errorf("a token with %s was accepted", name)
		}
	}
}

func TestJWT_ClientTokenRoundTrip(t *testing.T) {
	tk, _ := newTokens()
	customer, client := uuid.New(), uuid.New()
	signed, err := tk.IssueClient(customer, client, []string{"sub-accounts"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := tk.Verify(signed)
	if err != nil || got.CustomerID != customer || got.ClientID != client || !got.IsClient() || !got.HasScope("sub-accounts") || got.HasScope("other") {
		t.Fatalf("verify = %+v, %v; want customer %v, client %v, scope sub-accounts", got, err, customer, client)
	}
	own, _ := tk.Issue(customer)
	if p, _ := tk.Verify(own); p.HasScope("sub-accounts") {
		t.Error("a customer's own token holds a client scope")
	}
}

func TestJWT_RejectsMalformedClientClaims(t *testing.T) {
	tk, clk := newTokens()
	exp := jwt.NewNumericDate(clk.Now().Add(time.Minute))
	sub := uuid.NewString()
	for name, c := range map[string]claims{
		"client without scope":     {RegisteredClaims: jwt.RegisteredClaims{Subject: sub, ExpiresAt: exp}, ClientID: uuid.NewString()},
		"client id not a uuid":     {RegisteredClaims: jwt.RegisteredClaims{Subject: sub, ExpiresAt: exp}, ClientID: "nope", Scope: "sub-accounts"},
		"scope without a client":   {RegisteredClaims: jwt.RegisteredClaims{Subject: sub, ExpiresAt: exp}, Scope: "sub-accounts"},
		"the nil uuid as a client": {RegisteredClaims: jwt.RegisteredClaims{Subject: sub, ExpiresAt: exp}, ClientID: uuid.Nil.String(), Scope: "sub-accounts"},
	} {
		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(testKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tk.Verify(signed); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
