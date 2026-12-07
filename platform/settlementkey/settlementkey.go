// Package settlementkey is the grammar of a day's settlement intent keys: "settlement:<date>" for the first attempt and
// "settlement:<date>:<n>" (n >= 2) for an operator's retry. Treasury, pour and drizzlectl all read keys through it.
package settlementkey

import (
	"strconv"
	"strings"
	"time"
)

const prefix = "settlement:"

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
