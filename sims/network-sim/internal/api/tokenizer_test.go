package api

import (
	"strconv"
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

func TestLimiter_FullMapRefusesNewKeysAndServesKnownOnes(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	l := newLimiter(clk)
	for i := range maxBuckets {
		l.full[strconv.Itoa(i)] = clk.Now().Add(tokenInterval)
	}
	if wait, ok := l.allow("new"); ok || wait != tokenInterval || len(l.full) != maxBuckets {
		t.Errorf("a new key at the cap: allowed %v, wait %v, %d buckets", ok, wait, len(l.full))
	}
	if _, ok := l.allow("7"); !ok {
		t.Error("a known key at the cap was refused")
	}
	l.full["8"] = clk.Now()
	if _, ok := l.allow("other"); ok || len(l.full) != maxBuckets {
		t.Errorf("a second new key within one interval of a prune: allowed %v, %d buckets, want a refusal with no new prune", ok, len(l.full))
	}
	clk.Advance(tokenInterval)
	if _, ok := l.allow("new"); !ok || len(l.full) != 2 {
		t.Errorf("once the buckets refill, a new key: allowed %v with %d buckets, want the refilled ones dropped", ok, len(l.full))
	}
}
