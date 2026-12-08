// Package ratelimit is an in-memory token bucket per key that takes its time from platform/clock, and the client address
// a limit is keyed on, read from X-Forwarded-For only when the connection comes from a trusted proxy.
package ratelimit

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

// maxBuckets bounds a limiter's memory. At the cap, buckets that have refilled are dropped, at most once per interval so a
// stream of new keys cannot turn every call into a full scan under the lock; if none has refilled, a new key waits, since
// a caller can often make keys at will.
const maxBuckets = 100_000

// Limiter is a token bucket per key, kept as the time the bucket would next be full (GCRA). The counts live in one
// process's memory, so a service that limits runs as one replica.
type Limiter struct {
	clock    clock.Clock
	burst    int
	interval time.Duration
	mu       sync.Mutex
	full     map[string]time.Time
	pruned   time.Time
}

// New returns a limiter that allows burst calls per key at once, then one every interval.
func New(clk clock.Clock, burst int, interval time.Duration) *Limiter {
	return &Limiter{clock: clk, burst: burst, interval: interval, full: map[string]time.Time{}}
}

// Allow takes one call from key's bucket, or says how long until one is free.
func (l *Limiter) Allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	at := l.full[key]
	if at.Before(now) {
		at = now
	}
	if wait := at.Sub(now) - time.Duration(l.burst-1)*l.interval; wait > 0 {
		return wait, false
	}
	if _, known := l.full[key]; !known && len(l.full) >= maxBuckets {
		if now.Sub(l.pruned) >= l.interval {
			l.pruned = now
			for k, t := range l.full {
				if !t.After(now) {
					delete(l.full, k)
				}
			}
		}
		if len(l.full) >= maxBuckets {
			return l.interval, false
		}
	}
	l.full[key] = at.Add(l.interval)
	return 0, true
}

// ClientIP is the address a limit is keyed on. It is the connection's peer, unless the peer is in trusted: then
// X-Forwarded-For is read right to left, trusted hops skipped, and the first untrusted entry is the client (entries to
// its left are the caller's to write). An entry that does not parse, or a peer that does not, falls back to the peer as
// given.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	addr := peer.Addr().Unmap()
	if !inAny(addr, trusted) {
		return addr.String()
	}
	hops := forwarded(r)
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(hops[i])
		if err != nil {
			return addr.String()
		}
		addr = hop.Unmap()
		if !inAny(addr, trusted) {
			break
		}
	}
	return addr.String()
}

// ForwardedFor is the X-Forwarded-For value a server sends on when it calls another service for its own caller: the
// entries it received plus its peer's address.
func ForwardedFor(r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		peer = host
	}
	return strings.Join(append(forwarded(r), peer), ", ")
}

// ParsePrefixes reads a comma or space separated list of CIDR prefixes, such as "10.42.0.0/16, 127.0.0.1/32".
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR prefix such as 10.42.0.0/16", f)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func forwarded(r *http.Request) []string {
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hops = append(hops, h)
			}
		}
	}
	return hops
}

func inAny(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
