package chain

import (
	"errors"
	"testing"
)

func TestIsSubmitted_AlreadyKnownAndNonceTooLow(t *testing.T) {
	for _, text := range []string{
		"already known", // geth
		"nonce too low: next nonce 5, tx nonce 4", // geth
		"Nonce too low",
	} {
		if !isSubmitted(errors.New(text)) {
			t.Errorf("%q is not counted as submitted", text)
		}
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
