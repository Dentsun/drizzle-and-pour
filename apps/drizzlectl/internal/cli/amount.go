package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ParseAmount reads a decimal amount such as "100.00" or "4.5" into integer cents. It never goes through a float, and it
// refuses a sign, a third fraction digit and anything that overflows int64.
func ParseAmount(s string) (int64, error) {
	whole, frac, hasFrac := strings.Cut(s, ".")
	if !digits(whole) || (hasFrac && (!digits(frac) || len(frac) > 2)) {
		return 0, fmt.Errorf("amount %q: want dollars with at most two decimals, such as 100.00 or 4.5", s)
	}
	dollars, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || dollars > math.MaxInt64/100 {
		return 0, fmt.Errorf("amount %q is too large", s)
	}
	var fraction int64
	if hasFrac {
		fraction, _ = strconv.ParseInt((frac + "0")[:2], 10, 64)
	}
	if dollars*100 > math.MaxInt64-fraction {
		return 0, fmt.Errorf("amount %q is too large", s)
	}
	return dollars*100 + fraction, nil
}

// digits reports whether s is one or more ASCII digits.
func digits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}
