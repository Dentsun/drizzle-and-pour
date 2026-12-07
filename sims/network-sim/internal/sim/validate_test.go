package sim

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestAuthRequest_Validate(t *testing.T) {
	ok := AuthRequest{PAN: "9999420000000012", Expiry: "2912", AmountMinor: 450, MerchantID: "SIMCOFFEE000001"}
	cur, typ, err := ok.validate()
	if err != nil || cur != "840" || typ != "FIN" {
		t.Fatalf("a plain request: %q %q %v, want USD as 840 and FIN", cur, typ, err)
	}
	for name, mutate := range map[string]func(*AuthRequest){
		"short pan":         func(r *AuthRequest) { r.PAN = "123" },
		"letters in pan":    func(r *AuthRequest) { r.PAN = "99994200000000ab" },
		"expiry not YYMM":   func(r *AuthRequest) { r.Expiry = "12/29" },
		"negative amount":   func(r *AuthRequest) { r.AmountMinor = -1 },
		"amount over DE4":   func(r *AuthRequest) { r.AmountMinor = 1_000_000_000_000 },
		"no merchant":       func(r *AuthRequest) { r.MerchantID = " " },
		"unknown currency":  func(r *AuthRequest) { r.Currency = "XYZ" },
		"unknown auth type": func(r *AuthRequest) { r.AuthType = "INC" },
	} {
		r := ok
		mutate(&r)
		_, _, err := r.validate()
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		} else if strings.Contains(err.Error(), r.PAN) {
			t.Errorf("%s: the error repeats the card number", name)
		}
	}
	zero, eur := ok, ok
	zero.AmountMinor = 0
	eur.Currency = "EUR"
	if _, _, err := zero.validate(); err != nil {
		t.Errorf("a zero amount is a valid request (the issuer answers 13): %v", err)
	}
	if cur, _, err := eur.validate(); err != nil || cur != "978" {
		t.Errorf("EUR: %q %v, want 978", cur, err)
	}
}

func TestLoadRequest_Validate(t *testing.T) {
	card := LoadCard{PAN: "9999420000000012", Expiry: "2912"}
	ok := LoadRequest{Cards: []LoadCard{card}, RatePerSecond: 100, DurationSeconds: 300}
	tap, err := ok.validate()
	if err != nil || tap.AmountMinor != 100 || tap.MerchantID != "SIMCOFFEE000001" {
		t.Fatalf("a plain request: %+v %v, want the defaults of $1.00 at the coffee shop", tap, err)
	}
	for name, mutate := range map[string]func(*LoadRequest){
		"no cards":         func(r *LoadRequest) { r.Cards = nil },
		"too many cards":   func(r *LoadRequest) { r.Cards = make([]LoadCard, maxLoadCards+1) },
		"a bad card":       func(r *LoadRequest) { r.Cards = []LoadCard{card, {PAN: "12", Expiry: "2912"}} },
		"no rate":          func(r *LoadRequest) { r.RatePerSecond = 0 },
		"no duration":      func(r *LoadRequest) { r.DurationSeconds = 0 },
		"duration too big": func(r *LoadRequest) { r.DurationSeconds = 100000 },
		"negative amount":  func(r *LoadRequest) { r.AmountMinor = -5 },
	} {
		r := ok
		mutate(&r)
		_, err := r.validate()
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		} else if strings.Contains(err.Error(), card.PAN) {
			t.Errorf("%s: the error repeats a card number", name)
		}
	}
}

func TestTokenRequest_LogsNeverHoldTheCardNumber(t *testing.T) {
	var in TokenRequest
	in.Card = TokenCard{Number: "9999420000000012", Expiry: "2912"}
	in.Allowance.MerchantID = "SHOP30000000001"
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
		slog.New(h).Info("x", "request", in, "card", in.Card)
	}
	fmt.Fprintf(&buf, "%v %+v %#v %s", in, in, in, in.Card)
	if out := buf.String(); strings.Contains(out, "999942000000") || !strings.Contains(out, "0012") || !strings.Contains(out, "SHOP30000000001") {
		t.Errorf("want the last four and the merchant only, got:\n%s", out)
	}
}
