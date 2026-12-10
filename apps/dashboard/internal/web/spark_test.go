package web

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// sparkNow is the pages' test clock: a Sunday evening, UTC.
var sparkNow = time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func flat(n int, v int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestSparkFrom_IsLocalMidnightThirteenDaysBack(t *testing.T) {
	if got := sparkFrom(sparkNow); !got.Equal(at("2026-11-23T00:00:00Z")) {
		t.Errorf("UTC: %v, want 2026-11-23 00:00 UTC", got)
	}
	la, _ := time.LoadLocation("America/Los_Angeles")
	if got := sparkFrom(sparkNow.In(la)); !got.Equal(at("2026-11-23T08:00:00Z")) {
		t.Errorf("Los Angeles: %v, want Nov 23 midnight there (08:00 UTC)", got)
	}
}

func TestDailyPosted_WalksBackFromThePostedBalance(t *testing.T) {
	la, _ := time.LoadLocation("America/Los_Angeles")
	for _, c := range []struct {
		name  string
		now   time.Time
		posts []posting
		want  []int64
	}{
		{name: "no postings give 14 equal values", now: sparkNow, want: flat(14, 500)},
		{name: "a posting today changes only the last value", now: sparkNow,
			posts: []posting{{Amount: 200, CreatedAt: at("2026-12-06T09:00:00Z")}},
			want:  append(flat(13, 300), 500)},
		{name: "postings on several days", now: sparkNow,
			posts: []posting{
				{Amount: -50, CreatedAt: at("2026-12-06T09:00:00Z")}, // today
				{Amount: 100, CreatedAt: at("2026-12-01T23:59:59Z")}, // the last second of Dec 1
				{Amount: 400, CreatedAt: at("2026-11-23T00:00:00Z")}, // the first instant of the window, so in every day
			},
			want: append(append(flat(8, 450), flat(5, 550)...), 500)},
		{name: "a posting at 03:00 UTC lands on the day before in Los Angeles", now: sparkNow.In(la),
			posts: []posting{{Amount: 200, CreatedAt: at("2026-12-06T03:00:00Z")}},
			want:  append(flat(12, 300), 500, 500)},
	} {
		got := dailyPosted(500, c.posts, c.now)
		if len(got) != 14 {
			t.Fatalf("%s: %d values, want 14", c.name, len(got))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v (oldest first)", c.name, got, c.want)
		}
	}
}

// points parses "x,y x,y ..." back into numbers.
func points(t *testing.T, s string) (xs, ys []int64) {
	t.Helper()
	for _, p := range strings.Fields(s) {
		x, y, ok := strings.Cut(p, ",")
		xi, err1 := strconv.ParseInt(x, 10, 64)
		yi, err2 := strconv.ParseInt(y, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			t.Fatalf("bad point %q in %q", p, s)
		}
		xs, ys = append(xs, xi), append(ys, yi)
	}
	return xs, ys
}

func TestSparkPoints_FlatNegativeAndEnds(t *testing.T) {
	xs, ys := points(t, sparkPoints(flat(14, 700), 280, 48))
	if len(xs) != 14 {
		t.Fatalf("%d points, want 14", len(xs))
	}
	for _, y := range ys {
		if y != 24 {
			t.Fatalf("equal values give y %v, want a flat line at h/2 = 24", ys)
		}
	}
	if xs[0] != 0 || xs[13] != 280 {
		t.Errorf("x runs %d..%d, want 0..280", xs[0], xs[13])
	}

	_, ys = points(t, sparkPoints([]int64{-500, -100, 300, -900}, 280, 48))
	for _, y := range ys {
		if y < 0 || y > 48 {
			t.Errorf("y %v leaves 0..48", ys)
		}
	}
	if ys[2] != 0 || ys[3] != 48 {
		t.Errorf("y %v: the highest value should sit at the top (0) and the lowest at the bottom (48)", ys)
	}
}

func TestMoneyParts_SplitsCents(t *testing.T) {
	for _, c := range []struct {
		minor              int64
		currency           string
		wantWhole, wantCts string
	}{
		{128450, "USD", "$1,284", ".50"},
		{-300, "USD", "−$3", ".00"},
		{0, "USD", "$0", ".00"},
		{128450, "EUR", "1,284", ".50 EUR"},
	} {
		whole, cents := moneyParts(c.minor, c.currency)
		if whole != c.wantWhole || cents != c.wantCts {
			t.Errorf("moneyParts(%d, %s) = %q, %q; want %q, %q", c.minor, c.currency, whole, cents, c.wantWhole, c.wantCts)
		}
		if whole+cents != FormatMoney(c.minor, c.currency) {
			t.Errorf("the parts of %d %s do not join back to FormatMoney", c.minor, c.currency)
		}
	}
}
