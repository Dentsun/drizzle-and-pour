package pan_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/pan"
)

func TestGenerate_IsSixteenDigitsWithThePrefixAndALuhnCheckDigit(t *testing.T) {
	for range 200 {
		n, err := pan.Generate(nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(n) != 16 || !strings.HasPrefix(n, pan.Prefix) || !pan.Valid(n) {
			t.Fatalf("Generate() = %q, want 16 digits, prefix %s, Luhn-valid", n, pan.Prefix)
		}
	}
}

func TestPAN_AgentRange_LuhnValidAndRecognised(t *testing.T) {
	for range 200 {
		n, err := pan.GenerateWithPrefix(nil, pan.AgentPrefix)
		if err != nil {
			t.Fatal(err)
		}
		if len(n) != 16 || !strings.HasPrefix(n, "999943") || !pan.Valid(n) || !pan.IsAgentCard(n) {
			t.Fatalf("GenerateWithPrefix(AgentPrefix) = %q, want 16 digits, prefix 999943, Luhn-valid, recognised as an agent card", n)
		}
	}
}

func TestPAN_MainRange_IsNotAgent(t *testing.T) {
	for range 200 {
		n, err := pan.Generate(nil)
		if err != nil {
			t.Fatal(err)
		}
		if pan.IsAgentCard(n) {
			t.Fatalf("Generate() = %q, a main-range card must not be an agent card", n)
		}
	}
	for _, n := range []string{"", "99994", "9999420000000012", "4111111111111111"} {
		if pan.IsAgentCard(n) {
			t.Errorf("IsAgentCard(%q) = true", n)
		}
	}
}

func TestGenerateWithPrefix_RefusesAPrefixOfAnotherLength(t *testing.T) {
	for _, p := range []string{"", "99994", "9999430"} {
		if _, err := pan.GenerateWithPrefix(nil, p); err == nil {
			t.Errorf("GenerateWithPrefix(%q) succeeded, want an error", p)
		}
	}
}

func TestValid(t *testing.T) {
	for _, tc := range []struct {
		pan  string
		want bool
	}{
		{"9999420000000007", false}, // right shape, wrong check digit
		{"4111111111111111", true},  // a Luhn-valid number
		{"411111111111111", false},  // 15 digits
		{"41111111111111111", false},
		{"411111111111111a", false},
		{"", false},
	} {
		if got := pan.Valid(tc.pan); got != tc.want {
			t.Errorf("Valid(%q) = %v, want %v", tc.pan, got, tc.want)
		}
	}
}

func TestHash_IsHMACSHA256OverTheDigitsAsASCII(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	got := pan.Hash(key, "4111111111111111")
	// A vector from an independent implementation (Python hmac), so card-auth can check the same bytes.
	want, _ := hex.DecodeString("83293cc04eaeef77d4a416cb66315b2447bbefc8cbec33bad42a2e97c4f7cd1f")
	if !bytes.Equal(got, want) {
		t.Fatalf("Hash = %x, want %x", got, want)
	}
	if bytes.Equal(got, pan.Hash(key, "4111111111111129")) {
		t.Fatal("Hash must depend on the number")
	}
}

func TestLast4(t *testing.T) {
	if got := pan.Last4("4111111111111234"); got != "1234" {
		t.Fatalf("Last4 = %q", got)
	}
	for in, want := range map[string]string{"": "", "12": "12", "1234": "1234"} {
		if got := pan.Last4(in); got != want {
			t.Errorf("Last4(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeyFromEnv_RequiredAndLongEnough_UsedAsRawBytes(t *testing.T) {
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", "")
	if _, err := pan.KeyFromEnv(); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("unset: err = %v, want required", err)
	}
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", strings.Repeat("k", pan.MinKeyBytes-1))
	if _, err := pan.KeyFromEnv(); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Fatalf("short: err = %v, want at least 32 bytes", err)
	}
	// Hex-looking text stays text: the variable's own bytes are the key.
	want := strings.Repeat("ab", pan.MinKeyBytes/2)
	t.Setenv("DRIZZLE_PAN_HMAC_KEY", want)
	got, err := pan.KeyFromEnv()
	if err != nil || string(got) != want {
		t.Fatalf("KeyFromEnv = %q, %v; want %q", got, err, want)
	}
}
