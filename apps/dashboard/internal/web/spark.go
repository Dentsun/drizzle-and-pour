package web

import (
	"strconv"
	"strings"
	"time"
)

const sparkDays = 14

// sparkFrom is where the sparkline's postings start: local midnight, in the zone of now, 13 days before today.
func sparkFrom(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d-(sparkDays-1), 0, 0, 0, 0, now.Location())
}

// dailyPosted is the main account's posted balance at the end of each of the last 14 days in the zone of now, oldest
// first and today last: posted less every posting made at or after the next local midnight.
func dailyPosted(posted int64, posts []posting, now time.Time) []int64 {
	y, m, d := now.Date()
	vals := make([]int64, sparkDays)
	for i := range vals {
		// time.Date, not Add(24h): a day with a clock change is 23 or 25 hours long.
		end := time.Date(y, m, d-(sparkDays-1)+i+1, 0, 0, 0, 0, now.Location())
		v := posted
		for _, p := range posts {
			if !p.CreatedAt.Before(end) {
				v -= p.Amount
			}
		}
		vals[i] = v
	}
	return vals
}

// sparkPoints maps vals onto a w by h box as "x,y x,y ...", in integers: the first x is 0 and the last w, the highest
// value at the top (y 0) and the lowest at the bottom (y h). Equal values give a flat line at h/2.
func sparkPoints(vals []int64, w, h int64) string {
	if len(vals) == 0 {
		return ""
	}
	lo, hi := vals[0], vals[0]
	for _, v := range vals {
		lo, hi = min(lo, v), max(hi, v)
	}
	steps := max(int64(len(vals)-1), 1)
	pts := make([]string, len(vals))
	for i, v := range vals {
		y := h / 2
		if hi > lo {
			// (v-lo)*h overflows int64 only past about 1.9e17 minor units, far beyond any balance.
			y = h - (v-lo)*h/(hi-lo)
		}
		pts[i] = strconv.FormatInt(int64(i)*w/steps, 10) + "," + strconv.FormatInt(y, 10)
	}
	return strings.Join(pts, " ")
}

// moneyParts splits FormatMoney at its last ".", so the cents can be drawn smaller: "$1,284" ".50", "−$3" ".00",
// "1,284" ".50 EUR".
func moneyParts(minor int64, currency string) (whole, cents string) {
	s := FormatMoney(minor, currency)
	i := strings.LastIndex(s, ".")
	return s[:i], s[i:]
}
