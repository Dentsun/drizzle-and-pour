package server

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxMinor is the largest amount ISO 8583 field 4 holds (twelve digits).
	maxMinor = 999_999_999_999
	// Defaults for a new sub-account, equal to the cards table's column defaults.
	defaultPerTxnLimitMinor = 50_000
	defaultDailyLimitMinor  = 200_000

	maxListLen         = 100
	maxMerchantIDLen   = 15 // DE42
	maxNameRunes       = 100
	maxPANKeyAttempts  = 5
	cardExpiryYears    = 3
	expiryLayout       = "0601" // YYMM
	businessDateLayout = "2006-01-02"
)

var mccPattern = regexp.MustCompile(`^[0-9]{4}$`)

// cardExpiry is the issue month plus cardExpiryYears, as YYMM. Built from the month, not AddDate, which rolls 29 Feb to March.
func cardExpiry(issued time.Time) string {
	return time.Date(issued.Year()+cardExpiryYears, issued.Month(), 1, 0, 0, 0, 0, time.UTC).Format(expiryLayout)
}

func validLimit(n int64) bool { return n >= 1 && n <= maxMinor }

// normalizeMCCs returns the codes sorted without duplicates, or false when one is not four digits or there are too many.
func normalizeMCCs(in []string) ([]string, bool) {
	if len(in) > maxListLen {
		return nil, false
	}
	out := slices.Clone(in)
	for _, m := range out {
		if !mccPattern.MatchString(m) {
			return nil, false
		}
	}
	return sortedUnique(out), true
}

// normalizeMerchants trims each merchant ID and returns them sorted without duplicates, or false when one is empty,
// longer than DE42 or not printable ASCII.
func normalizeMerchants(in []string) ([]string, bool) {
	if len(in) > maxListLen {
		return nil, false
	}
	out := make([]string, len(in))
	for i, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || len(m) > maxMerchantIDLen {
			return nil, false
		}
		for j := range len(m) {
			if m[j] < 0x20 || m[j] > 0x7e {
				return nil, false
			}
		}
		out[i] = m
	}
	return sortedUnique(out), true
}

// sortedUnique never returns nil, so an empty list is [] in JSON and an empty array in the database.
func sortedUnique(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// validName is the rule for the names of sub-accounts and API clients: 1 to 100 characters, no control characters.
func validName(name string) bool {
	n := utf8.RuneCountInString(name)
	return n >= 1 && n <= maxNameRunes && strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
}
