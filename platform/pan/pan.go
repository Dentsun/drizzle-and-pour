// Package pan generates and hashes card numbers. accounts-api issues them, card-auth and pour hash the numbers they
// read from messages and clearing records, so all three must produce the same bytes (ADR 0042).
package pan

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"strconv"
	"strings"
)

const (
	// Prefix is the synthetic BIN of main-account cards: no real network issues cards that start with it.
	Prefix = "999942"
	// AgentPrefix is the BIN of sub-account (agent) cards. The network knows an agent's card from this range alone.
	AgentPrefix = "999943"
	// Length is the number of digits in a card number.
	Length     = 16
	bodyDigits = Length - len(Prefix) - 1
)

// Generate returns a random Luhn-valid main-range number: the prefix, nine random digits and the check digit.
// r is the randomness source; nil means crypto/rand.
func Generate(r io.Reader) (string, error) { return GenerateWithPrefix(r, Prefix) }

// GenerateWithPrefix is Generate for another range. The prefix must be as long as Prefix, so every range has the same
// number of random digits.
func GenerateWithPrefix(r io.Reader, prefix string) (string, error) {
	if len(prefix) != len(Prefix) {
		return "", fmt.Errorf("pan: prefix %q is not %d digits", prefix, len(Prefix))
	}
	if r == nil {
		r = rand.Reader
	}
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(bodyDigits)), nil)
	n, err := rand.Int(r, limit)
	if err != nil {
		return "", fmt.Errorf("pan: %w", err)
	}
	partial := fmt.Sprintf("%s%0*d", prefix, bodyDigits, n)
	return partial + strconv.Itoa(luhnCheckDigit(partial)), nil
}

// IsAgentCard reports whether the number is in the sub-account range.
func IsAgentCard(pan string) bool { return strings.HasPrefix(pan, AgentPrefix) }

// Valid reports whether s is 16 ASCII digits with a correct Luhn check digit.
func Valid(s string) bool {
	if len(s) != Length {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return luhnCheckDigit(s[:Length-1]) == int(s[Length-1]-'0')
}

// Hash is HMAC-SHA256 under key over the number's digits as ASCII, as 32 raw bytes. Events and the cards table keep
// the raw bytes; hex is only for display (ADR 0042).
func Hash(key []byte, pan string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(pan))
	return mac.Sum(nil)
}

// MinKeyBytes is the shortest HMAC key accepted: the size of the hash output.
const MinKeyBytes = 32

// KeyFromEnv reads the HMAC key from DRIZZLE_PAN_HMAC_KEY (required, at least MinKeyBytes). The variable's bytes are
// the key as they are, with no hex or base64 decoding, so every service hashes alike.
func KeyFromEnv() ([]byte, error) {
	key := []byte(os.Getenv("DRIZZLE_PAN_HMAC_KEY"))
	switch {
	case len(key) == 0:
		return nil, errors.New("config: DRIZZLE_PAN_HMAC_KEY is required")
	case len(key) < MinKeyBytes:
		return nil, fmt.Errorf("config: DRIZZLE_PAN_HMAC_KEY must be at least %d bytes", MinKeyBytes)
	}
	return key, nil
}

// Last4 is the last four digits, the only part of a number that is stored or shown after issue.
func Last4(pan string) string {
	if len(pan) < 4 {
		return pan
	}
	return pan[len(pan)-4:]
}

// luhnCheckDigit returns the digit that makes partial plus that digit pass the Luhn check.
func luhnCheckDigit(partial string) int {
	sum := 0
	for i := range len(partial) {
		d := int(partial[len(partial)-1-i] - '0')
		if i%2 == 0 { // the digit next to the check digit is doubled
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return (10 - sum%10) % 10
}
