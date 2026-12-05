package sim

import (
	"errors"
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
