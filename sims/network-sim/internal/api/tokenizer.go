package api

import (
	"context"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/db"
)

// The browser tokenizer (ADR 0087): a payer's browser on a merchant's page calls the payment-token route directly, so
// the merchant only ever receives the token. Each merchant allows its own page origins; there is no wildcard and no
// credentials, and every call that passes the origin check, browser or server, is rate limited per client and merchant.

const (
	// tokenBurst and tokenInterval are the payment-token limit per client and merchant: a burst of 10, then 20 a minute.
	tokenBurst    = 10
	tokenInterval = 3 * time.Second
	// maxBuckets bounds the limiter's memory. At the cap, buckets that have refilled are dropped, at most once per
	// tokenInterval so a stream of new keys cannot turn every call into a full scan under the lock; if none has refilled,
	// a new key waits, since merchant IDs only need to be well formed and one client could otherwise make keys at will.
	maxBuckets = 100_000
)

// limiter is a token bucket per key, kept as the time the bucket would next be full (GCRA).
type limiter struct {
	clock  clock.Clock
	mu     sync.Mutex
	full   map[string]time.Time
	pruned time.Time
}

func newLimiter(clk clock.Clock) *limiter {
	return &limiter{clock: clk, full: map[string]time.Time{}}
}

// allow takes one call from key's bucket, or says how long until one is free.
func (l *limiter) allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	at := l.full[key]
	if at.Before(now) {
		at = now
	}
	if wait := at.Sub(now) - (tokenBurst-1)*tokenInterval; wait > 0 {
		return wait, false
	}
	if _, known := l.full[key]; !known && len(l.full) >= maxBuckets {
		if now.Sub(l.pruned) >= tokenInterval {
			l.pruned = now
			for k, t := range l.full {
				if !t.After(now) {
					delete(l.full, k)
				}
			}
		}
		if len(l.full) >= maxBuckets {
			return tokenInterval, false
		}
	}
	l.full[key] = at.Add(tokenInterval)
	return 0, true
}

// clientIP is the connection's address. A forwarded-for header is not read: the caller writes it.
// shortcut: behind a proxy every caller shares the proxy's address; read the proxy's header once one is deployed.
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func rateLimited(wait time.Duration) (reply, string) {
	return errorReply(http.StatusTooManyRequests, "rate_limited", "too many payment token requests"), strconv.Itoa(int(math.Ceil(wait.Seconds())))
}

func originNotAllowed() reply {
	return errorReply(http.StatusForbidden, "origin_not_allowed", "this page's origin may not call the payment-token route for this merchant")
}

// paymentTokenPreflight answers the browser's CORS preflight. It carries no body, so no merchant: an origin passes
// when any merchant allows it, and the POST then checks the body's merchant.
func (h *Handler) paymentTokenPreflight(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Origin")
	origin := r.Header.Get("Origin")
	allowed := false
	if origin != "" {
		var err error
		if allowed, err = h.q.AnyMerchantAllowsOrigin(r.Context(), origin); err != nil {
			slog.Error("origin check failed", "err", err)
			write(w, unavailable(), false)
			return
		}
	}
	if !allowed {
		write(w, originNotAllowed(), false)
		return
	}
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", origin)
	hd.Set("Access-Control-Allow-Methods", "POST")
	hd.Set("Access-Control-Allow-Headers", "Content-Type, Idempotency-Key, traceparent")
	hd.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// admitToken runs the origin check and the rate limit of a payment-token call, writing the refusal when it fails.
// merchant is the body's, or empty when the body did not parse or names no well-formed merchant. An allowed origin
// gets its CORS headers before any reply, so the merchant's page can read a refusal and a 429's Retry-After too.
func (h *Handler) admitToken(w http.ResponseWriter, r *http.Request, merchant string) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		var allowed bool
		var err error
		if merchant != "" {
			allowed, err = h.q.MerchantAllowsOrigin(r.Context(), db.MerchantAllowsOriginParams{MerchantID: merchant, Origin: origin})
		} else {
			// No merchant to check against: the body is refused next with 400, and an origin some merchant allows may read why.
			allowed, err = h.q.AnyMerchantAllowsOrigin(r.Context(), origin)
		}
		if err != nil {
			slog.Error("origin check failed", "err", err)
			write(w, unavailable(), false)
			return false
		}
		if !allowed {
			write(w, originNotAllowed(), false)
			return false
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
	}
	if wait, ok := h.tokens.allow(clientIP(r) + "|" + merchant); !ok {
		refusal, retry := rateLimited(wait)
		w.Header().Set("Retry-After", retry)
		write(w, refusal, false)
		return false
	}
	return true
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

type merchantKey struct{}

// noteMerchant names the request's merchant in its request log line.
func noteMerchant(r *http.Request, merchant string) {
	if p, ok := r.Context().Value(merchantKey{}).(*string); ok {
		*p = merchant
	}
}

// logged writes one line per request: method, path, status, merchant and duration. Never a header, a query or the
// body, which can hold a card number or a key.
func (h *Handler) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := h.clock.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		var merchant string
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), merchantKey{}, &merchant)))
		slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "merchant", merchant, "duration", h.clock.Now().Sub(start))
	})
}
