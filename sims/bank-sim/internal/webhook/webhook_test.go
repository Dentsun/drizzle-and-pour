package webhook

import "testing"

func TestSign_IsHMACSHA256HexWithPrefix(t *testing.T) {
	// The published HMAC-SHA256 test vector for key "key".
	got := Sign("key", []byte("The quick brown fox jumps over the lazy dog"))
	if want := "sha256=f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
