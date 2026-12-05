package server

import (
	"strings"
	"testing"
)

func TestValidIdempotencyKey(t *testing.T) {
	for key, want := range map[string]bool{
		"k-1":                         true,
		"":                            false,
		strings.Repeat("a", 255):      true,
		strings.Repeat("a", 256):      false,
		"has space":                   false,
		"tab\there":                   false,
		"high\xffbyte":                false,
		"caf\u00e9":                   false,
		"~!@#$%^&*()_+-=[]{}|;:,.<>?": true,
	} {
		if got := validIdempotencyKey(key); got != want {
			t.Errorf("validIdempotencyKey(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]struct {
		email string
		ok    bool
	}{
		"Alice@Example.com":  {"alice@example.com", true},
		"  a@example.com ":   {"a@example.com", true},
		"not-an-email":       {"", false},
		"Alice <a@b.com>":    {"", false},
		"j\u00fcrgen@b.com":  {"", false},
		"a@b\u00e9.com":      {"", false},
		"\u0130@example.com": {"", false}, // Go and Postgres lower() disagree on this one
	} {
		got, ok := normalizeEmail(in)
		if ok != want.ok || (ok && got != want.email) {
			t.Errorf("normalizeEmail(%q) = %q, %v; want %q, %v", in, got, ok, want.email, want.ok)
		}
	}
}
