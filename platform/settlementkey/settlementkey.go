// Package settlementkey is the grammar of a day's settlement intent keys: "settlement:<date>" for the first attempt and
// "settlement:<date>:<n>" (n >= 2) for an operator's retry. It also builds the idempotency keys of the operator's
// recovery calls. Treasury, pour, drizzlectl and the dashboard all read and build keys through it.
package settlementkey

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const prefix = "settlement:"

// RetryKey is the idempotency key of pour's RetrySettlement that makes date's n-th settlement intent (n >= 2).
func RetryKey(date string, n int) string { return "retry:" + date + ":" + strconv.Itoa(n) }

// ResolveUnverifiedKey is the idempotency key of pour's ResolveUnverified: the same note on the same day is one call.
func ResolveUnverifiedKey(date, note string) string {
	return "resolve-unverified:" + date + ":" + noteHash(note)
}

// ResolveExceptionKey is the idempotency key of recon's ResolveException: the same note on the same exception is one
// call.
func ResolveExceptionKey(id, note string) string { return "resolve:" + id + ":" + noteHash(note) }

func noteHash(note string) string {
	sum := sha256.Sum256([]byte(note))
	return hex.EncodeToString(sum[:])
}

// Key is the n-th settlement intent of date: n == 1 is the first attempt.
func Key(date string, n int) string {
	if n == 1 {
		return prefix + date
	}
	return prefix + date + ":" + strconv.Itoa(n)
}

// Parse returns the date and attempt number of a settlement key. Only the canonical form is accepted (a YYYY-MM-DD
// date; n in decimal, at least 2, with no sign or leading zero), so one intent has exactly one key.
func Parse(key string) (date string, n int, ok bool) {
	rest, found := strings.CutPrefix(key, prefix)
	if !found {
		return "", 0, false
	}
	date, num, retry := strings.Cut(rest, ":")
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return "", 0, false
	}
	if !retry {
		return date, 1, true
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 2 || strconv.Itoa(n) != num {
		return "", 0, false
	}
	return date, n, true
}
