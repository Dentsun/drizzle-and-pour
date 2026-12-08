package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestRateLimit_RefillsWithTheClock(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	l := New(clk, 10, 3*time.Second)
	allowed := func(key string) int {
		n := 0
		for range 100 {
			if _, ok := l.Allow(key); !ok {
				break
			}
			n++
		}
		return n
	}
	if n := allowed("a"); n != 10 {
		t.Fatalf("burst %d, want 10", n)
	}
	if wait, ok := l.Allow("a"); ok || wait != 3*time.Second {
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

func TestRateLimit_FullMapRefusesNewKeysAndServesKnownOnes(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	interval := 3 * time.Second
	l := New(clk, 10, interval)
	for i := range maxBuckets {
		l.full[strconv.Itoa(i)] = clk.Now().Add(interval)
	}
	if wait, ok := l.Allow("new"); ok || wait != interval || len(l.full) != maxBuckets {
		t.Errorf("a new key at the cap: allowed %v, wait %v, %d buckets", ok, wait, len(l.full))
	}
	if _, ok := l.Allow("7"); !ok {
		t.Error("a known key at the cap was refused")
	}
	l.full["8"] = clk.Now()
	if _, ok := l.Allow("other"); ok || len(l.full) != maxBuckets {
		t.Errorf("a second new key within one interval of a prune: allowed %v, %d buckets, want a refusal with no new prune", ok, len(l.full))
	}
	clk.Advance(interval)
	if _, ok := l.Allow("new"); !ok || len(l.full) != 2 {
		t.Errorf("once the buckets refill, a new key: allowed %v with %d buckets, want the refilled ones dropped", ok, len(l.full))
	}
}

func TestClientIP(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}
	for name, tc := range map[string]struct {
		peer      string
		forwarded []string
		trusted   []netip.Prefix
		want      string
	}{
		"no trust ignores the header":            {"203.0.113.9:5000", []string{"198.51.100.1"}, nil, "203.0.113.9"},
		"an untrusted peer's header is ignored":  {"203.0.113.9:5000", []string{"198.51.100.1"}, proxies, "203.0.113.9"},
		"a trusted peer without a header":        {"10.42.0.7:5000", nil, proxies, "10.42.0.7"},
		"a trusted peer names the client":        {"10.42.0.7:5000", []string{"198.51.100.1"}, proxies, "198.51.100.1"},
		"a spoofed entry left of the real one":   {"10.42.0.7:5000", []string{"192.0.2.66, 198.51.100.1"}, proxies, "198.51.100.1"},
		"trusted hops are skipped":               {"10.42.0.7:5000", []string{"198.51.100.1, 10.42.0.3"}, proxies, "198.51.100.1"},
		"repeated headers read as one list":      {"10.42.0.7:5000", []string{"192.0.2.66", "198.51.100.1"}, proxies, "198.51.100.1"},
		"an unparsable entry falls back to peer": {"10.42.0.7:5000", []string{"198.51.100.1, junk"}, proxies, "10.42.0.7"},
		"an IPv4-mapped peer is unmapped":        {"[::ffff:10.42.0.7]:5000", []string{"198.51.100.1"}, proxies, "198.51.100.1"},
		"every hop trusted gives the leftmost":   {"10.42.0.7:5000", []string{"10.42.0.1, 10.42.0.3"}, proxies, "10.42.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.RemoteAddr = tc.peer
			for _, v := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := ClientIP(r, tc.trusted); got != tc.want {
				t.Fatalf("ClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParsePrefixes(t *testing.T) {
	got, err := ParsePrefixes("10.42.0.0/16, 127.0.0.1/32,fd00::/8")
	if err != nil || len(got) != 3 || got[1] != netip.MustParsePrefix("127.0.0.1/32") {
		t.Fatalf("ParsePrefixes = %v, %v", got, err)
	}
	if _, err := ParsePrefixes("10.42.0.0/16, 10.0.0.1"); err == nil {
		t.Fatal("an address without a prefix length was accepted")
	}
}

func TestForwardedFor_AppendsThePeer(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.RemoteAddr = "203.0.113.9:5000"
	if got := ForwardedFor(r); got != "203.0.113.9" {
		t.Fatalf("no header: %q", got)
	}
	r.Header.Add("X-Forwarded-For", "192.0.2.66")
	r.Header.Add("X-Forwarded-For", "198.51.100.1")
	if got := ForwardedFor(r); got != "192.0.2.66, 198.51.100.1, 203.0.113.9" {
		t.Fatalf("with headers: %q", got)
	}
}
