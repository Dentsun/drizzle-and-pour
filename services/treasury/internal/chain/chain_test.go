package chain

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestIsSubmitted_AlreadyKnownAndNonceTooLow(t *testing.T) {
	for _, text := range []string{
		"already known", // geth
		"nonce too low: next nonce 5, tx nonce 4", // geth
		"transaction already imported",            // Anvil, the same bytes again
		"nonce too low",                           // Anvil, the nonce already mined
	} {
		if !isSubmitted(errors.New(text)) {
			t.Errorf("%q is not counted as submitted", text)
		}
	}
}

func TestRedact_DropsTheRPCURL(t *testing.T) {
	err := redact(&url.Error{Op: "Post", URL: "https://rpc.example/v2/secret-key", Err: errors.New("dial tcp: refused")})
	if strings.Contains(err.Error(), "secret-key") || !strings.Contains(err.Error(), "dial tcp: refused") {
		t.Fatalf("redacted error %q, want the cause without the URL", err)
	}
	if redact(nil) != nil {
		t.Fatal("redact(nil) is not nil")
	}
}

func TestIsSubmitted_ReplacementUnderpriced_False(t *testing.T) {
	for _, text := range []string{"replacement transaction underpriced", "insufficient funds for gas * price + value", "connection refused"} {
		if isSubmitted(errors.New(text)) {
			t.Errorf("%q is counted as submitted", text)
		}
	}
	if isSubmitted(nil) {
		t.Error("nil is counted as submitted")
	}
}
