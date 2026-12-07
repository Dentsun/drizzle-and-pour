package settlementkey_test

import (
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
)

func TestParse_CanonicalKeysOnly(t *testing.T) {
	for _, tc := range []struct {
		key  string
		date string
		n    int
	}{
		{"settlement:2026-12-05", "2026-12-05", 1},
		{"settlement:2026-12-05:2", "2026-12-05", 2},
		{"settlement:2026-12-05:10", "2026-12-05", 10},
	} {
		date, n, ok := settlementkey.Parse(tc.key)
		if !ok || date != tc.date || n != tc.n {
			t.Errorf("Parse(%q) = %q, %d, %v; want %q, %d, true", tc.key, date, n, ok, tc.date, tc.n)
		}
	}
	for _, key := range []string{
		"settlement:2026-12-05:1", "settlement:2026-12-05:0", "settlement:2026-12-05:02", "settlement:2026-12-05:+2",
		"settlement:2026-12-05:-2", "settlement:2026-12-05:x", "settlement:2026-12-05:", "settlement:2026-13-05",
		"settlement:2026-12-5", "settlement:", "liq:2026-12-05", "cancel:settlement:2026-12-05", "settlement:2026-12-05:2:3",
	} {
		if date, n, ok := settlementkey.Parse(key); ok {
			t.Errorf("Parse(%q) = %q, %d, true; want refused", key, date, n)
		}
	}
}

func TestRecoveryKeys(t *testing.T) {
	const okHash = "2689367b205c16ce32ed4200942b8b8b1e262dfc70d9bc9fbc77c49699a4f1df" // sha256("ok")
	for got, want := range map[string]string{
		settlementkey.RetryKey("2026-12-05", 2):                "retry:2026-12-05:2",
		settlementkey.ResolveUnverifiedKey("2026-12-05", "ok"): "resolve-unverified:2026-12-05:" + okHash,
		settlementkey.ResolveExceptionKey("ex-1", "ok"):        "resolve:ex-1:" + okHash,
	} {
		if got != want {
			t.Errorf("key %q, want %q", got, want)
		}
	}
}

func TestKey_FirstAndRetry(t *testing.T) {
	if got := settlementkey.Key("2026-12-05", 1); got != "settlement:2026-12-05" {
		t.Errorf("Key(date, 1) = %q", got)
	}
	if got := settlementkey.Key("2026-12-05", 2); got != "settlement:2026-12-05:2" {
		t.Errorf("Key(date, 2) = %q", got)
	}
	for _, n := range []int{1, 2, 17} {
		if date, got, ok := settlementkey.Parse(settlementkey.Key("2026-12-05", n)); !ok || date != "2026-12-05" || got != n {
			t.Errorf("Parse(Key(date, %d)) = %q, %d, %v", n, date, got, ok)
		}
	}
}
