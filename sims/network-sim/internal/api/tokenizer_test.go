package api

import (
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestLimiter_BurstOf10Then20AMinute(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	l := newLimiter(clk)
	allowed := func(key string) int {
		n := 0
		for range 100 {
			if _, ok := l.allow(key); !ok {
				break
			}
			n++
		}
		return n
	}
	if n := allowed("a"); n != 10 {
		t.Fatalf("burst %d, want 10", n)
	}
	if wait, ok := l.allow("a"); ok || wait != 3*time.Second {
		t.Errorf("over the burst: wait %v allowed %v, want a 3s wait", wait, ok)
	}
	if n := allowed("b"); n != 10 {
		t.Errorf("another key's burst %d, want 10: keys do not share a bucket", n)
	}
	clk.Advance(time.Minute)
	if n := allowed("a"); n != 10 {
		t.Errorf("after a minute %d, want the burst of 10 back and never more", n)
	}
	total := 0
	for range 60 {
		clk.Advance(time.Second)
		total += allowed("a")
	}
	if total != 20 {
		t.Errorf("%d calls over a minute once the burst is spent, want 20", total)
	}
}
