//go:build integration

package service

import (
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestHoldExpiry_FromDE15(t *testing.T) {
	end := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, 23, 59, 59, 999_999_000, time.UTC)
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		now  time.Time
		p    tap
		want time.Time
	}{
		{"the date plus seven days", now, tap{de15: "1205", amount: 450}, end(2026, 12, 12)},
		{"lodging gets thirty days", now, tap{de15: "1205", amount: 450, mcc: "7011"}, end(2027, 1, 4)},
		{"absent falls back to the clock", now, tap{amount: 450}, now.Add(7 * 24 * time.Hour)},
		{"a year boundary picks the old year", time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC), tap{de15: "1231", amount: 450}, end(2027, 1, 7)},
		{"a year boundary picks the new year", time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC), tap{de15: "0101", amount: 450}, end(2027, 1, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvAt(t, 1_000_000, roomyOptions(), clock.NewFake(tc.now))
			tc.p.lifecycle, tc.p.stan = lc(1), stanOf(1)
			if reply := e.send(e.client(), tc.p.msg()); code(reply) != "00" {
				t.Fatalf("code %s, want 00", code(reply))
			}
			holds := e.ledger.PlaceHolds()
			if len(holds) != 1 {
				t.Fatalf("%d PlaceHold calls, want 1", len(holds))
			}
			if got := holds[0].GetExpiresAt().AsTime(); !got.Equal(tc.want) {
				t.Errorf("hold expires %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAuth_BadDE15_FormatError(t *testing.T) {
	e := newEnvAt(t, 1_000_000, roomyOptions(), clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)))
	reply := e.send(e.client(), tap{lifecycle: lc(1), stan: stanOf(1), amount: 450, de15: "1399"}.msg())
	if code(reply) != "30" {
		t.Errorf("code %s, want 30", code(reply))
	}
	if n := len(e.ledger.PlaceHolds()); n != 0 {
		t.Errorf("%d holds placed for a bad business date", n)
	}
}
