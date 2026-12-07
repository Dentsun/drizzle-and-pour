//go:build integration

package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

func (a *acq) preflight(t *testing.T, origin string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodOptions, "/v1/acquirer/payment_tokens", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type,idempotency-key,traceparent")
	return a.serve(t, req)
}

func corsHeaders(h http.Header) []string {
	var got []string
	for name := range h {
		if strings.HasPrefix(name, "Access-Control-") {
			got = append(got, name)
		}
	}
	return got
}

// The preflight carries no merchant, so it accepts an origin that any merchant allows; the POST then checks the merchant.
func TestPreflight_AllowedOrigin_Answers204WithOrigin(t *testing.T) {
	a := newAcq(t)
	for _, origin := range []string{shopOrigin, otherOrigin} {
		rec := a.preflight(t, origin)
		h := rec.Header()
		if rec.Code != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("%s: %d allow-origin %q, want 204 naming the origin", origin, rec.Code, h.Get("Access-Control-Allow-Origin"))
		}
		if h.Get("Access-Control-Allow-Methods") != "POST" || h.Get("Access-Control-Max-Age") != "600" || h.Get("Vary") != "Origin" {
			t.Errorf("%s: methods %q, max-age %q, vary %q", origin, h.Get("Access-Control-Allow-Methods"), h.Get("Access-Control-Max-Age"), h.Get("Vary"))
		}
		allowed := strings.ToLower(h.Get("Access-Control-Allow-Headers"))
		for _, want := range []string{"content-type", "idempotency-key", "traceparent"} {
			if !strings.Contains(allowed, want) {
				t.Errorf("%s: allow-headers %q lacks %s", origin, allowed, want)
			}
		}
	}
}

func preflightResult(rec *httptest.ResponseRecorder) (string, error) {
	if rec.Code != http.StatusNoContent {
		return "", fmt.Errorf("status %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Access-Control-Allow-Origin") + " " + rec.Header().Get("Access-Control-Allow-Headers"), nil
}

func TestPreflight_Duplicate(t *testing.T) {
	a := newAcq(t)
	idempotencytest.Duplicate(t, func() (string, error) { return preflightResult(a.preflight(t, shopOrigin)) })
}

func TestPreflight_Concurrent(t *testing.T) {
	a := newAcq(t)
	idempotencytest.Concurrent(t, 8, func() (string, error) { return preflightResult(a.preflight(t, shopOrigin)) })
}

func TestPreflight_UnknownOrigin_NoCORSHeaders(t *testing.T) {
	a := newAcq(t)
	for _, origin := range []string{"https://evil.example", "http://localhost:8083", "http://LOCALHOST:8082", "null", ""} {
		rec := a.preflight(t, origin)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Vary") != "Origin" {
			t.Errorf("%q: %d vary %q, want 403 with Vary: Origin", origin, rec.Code, rec.Header().Get("Vary"))
		}
		if got := corsHeaders(rec.Header()); len(got) != 0 {
			t.Errorf("%q: CORS headers %v on a refused preflight", origin, got)
		}
	}
}

func TestPaymentToken_OriginNotForMerchant_Refused(t *testing.T) {
	a := newAcq(t)
	// otherOrigin passes the preflight (another merchant allows it) but not the POST for the shop.
	for _, origin := range []string{otherOrigin, "https://evil.example"} {
		rec := a.tokenFrom(t, origin, "k1", a.tokenBody(shopID, 3500))
		if rec.Code != http.StatusForbidden || field(t, rec.Body.String(), "error") != "origin_not_allowed" {
			t.Errorf("%s: %d %s, want 403 origin_not_allowed", origin, rec.Code, rec.Body.String())
		}
		if got := corsHeaders(rec.Header()); len(got) != 0 {
			t.Errorf("%s: CORS headers %v on a refused call", origin, got)
		}
	}
	if n := a.count(t, "payment_tokens") + a.count(t, "idempotency_replies"); n != 0 {
		t.Errorf("%d rows after the refusals, want none: no token and no claim", n)
	}
	if rec := a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500)); rec.Code != http.StatusCreated {
		t.Errorf("the shop's own origin after the refusals: %d %s, want 201", rec.Code, rec.Body.String())
	}
}

// A body with no readable merchant cannot be checked against one merchant's origins: an origin some merchant allows
// reads the 400, any other gets the 403.
func TestPaymentToken_UnreadableMerchant_AllowedOriginReads400(t *testing.T) {
	a := newAcq(t)
	for name, body := range map[string]string{"truncated body": `{"allowance":`, "ill-formed merchant": a.tokenBody("  bad id  ", 3500)} {
		rec := a.tokenFrom(t, shopOrigin, "k1", body)
		if rec.Code != http.StatusBadRequest || field(t, rec.Body.String(), "error") != "invalid_request" ||
			rec.Header().Get("Access-Control-Allow-Origin") != shopOrigin || rec.Header().Get("Vary") != "Origin" {
			t.Errorf("%s from the shop: %d %s allow-origin %q, want a readable 400", name, rec.Code, rec.Body.String(), rec.Header().Get("Access-Control-Allow-Origin"))
		}
		rec = a.tokenFrom(t, "https://evil.example", "k1", body)
		if rec.Code != http.StatusForbidden || len(corsHeaders(rec.Header())) != 0 {
			t.Errorf("%s from an unknown origin: %d with CORS headers %v, want 403 and none", name, rec.Code, corsHeaders(rec.Header()))
		}
	}
}

// The key is read before the body, so its 400 comes before the origin check: Vary but no CORS headers.
func TestPaymentToken_MissingKey_400VariesOnOrigin(t *testing.T) {
	a := newAcq(t)
	rec := a.tokenFrom(t, shopOrigin, "", a.tokenBody(shopID, 3500))
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Vary") != "Origin" || len(corsHeaders(rec.Header())) != 0 {
		t.Errorf("%d vary %q CORS headers %v, want 400 with Vary: Origin and no CORS headers", rec.Code, rec.Header().Get("Vary"), corsHeaders(rec.Header()))
	}
}

// burst sends calls with fresh keys until one is refused, and returns how many were created.
func (a *acq) burst(t *testing.T, origin, merchant, remote string, upTo int) (created int, refused *httptest.ResponseRecorder) {
	t.Helper()
	for i := range upTo {
		req := httptest.NewRequest(http.MethodPost, "/v1/acquirer/payment_tokens", strings.NewReader(a.tokenBody(merchant, 3500)))
		req.Header.Set("Idempotency-Key", fmt.Sprintf("burst-%s-%s-%d-%d", remote, merchant, a.clock.Now().Unix(), i))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.RemoteAddr = remote + ":40000"
		rec := a.serve(t, req)
		if rec.Code != http.StatusCreated {
			return created, rec
		}
		created++
	}
	return created, nil
}

// Server-to-server calls send no Origin and are not CORS calls, but they share the per-client limit.
func TestPaymentToken_NoOrigin_StillWorksRateLimited(t *testing.T) {
	a := newAcq(t)
	created, refused := a.burst(t, "", shopID, "192.0.2.10", 20)
	if created != tokenBurst || refused == nil || refused.Code != http.StatusTooManyRequests {
		t.Fatalf("%d created before %v, want %d and then 429", created, refused, tokenBurst)
	}
	if got := corsHeaders(refused.Header()); len(got) != 0 {
		t.Errorf("CORS headers %v on a call with no Origin", got)
	}
}

func TestPaymentToken_RateLimited_429WithRetryAfter(t *testing.T) {
	a := newAcq(t)
	created, refused := a.burst(t, shopOrigin, shopID, "192.0.2.10", 20)
	if created != 10 || refused == nil || refused.Code != http.StatusTooManyRequests {
		t.Fatalf("%d created before %v, want a burst of 10 and then 429", created, refused)
	}
	h := refused.Header()
	if h.Get("Retry-After") != "3" || field(t, refused.Body.String(), "error") != "rate_limited" {
		t.Errorf("Retry-After %q, body %s, want 3 seconds (20 a minute) and rate_limited", h.Get("Retry-After"), refused.Body.String())
	}
	if h.Get("Access-Control-Allow-Origin") != shopOrigin || !strings.Contains(h.Get("Access-Control-Expose-Headers"), "Retry-After") {
		t.Errorf("allow-origin %q, expose %q: the merchant's page must be able to read the 429 and its Retry-After",
			h.Get("Access-Control-Allow-Origin"), h.Get("Access-Control-Expose-Headers"))
	}
	if n, _ := a.burst(t, "", shopID, "192.0.2.11", 1); n != 1 {
		t.Error("another client was limited too: the limit is per client")
	}
	if n, _ := a.burst(t, "", otherID, "192.0.2.10", 1); n != 1 {
		t.Error("the same client for another merchant was limited too: the limit is per merchant")
	}
	a.clock.Advance(3 * time.Second)
	if n, _ := a.burst(t, shopOrigin, shopID, "192.0.2.10", 5); n != 1 {
		t.Errorf("%d created three seconds later, want exactly 1 (20 a minute)", n)
	}
	a.clock.Advance(time.Hour)
	if n, _ := a.burst(t, shopOrigin, shopID, "192.0.2.10", 20); n != 10 {
		t.Errorf("%d created after an idle hour, want the burst of 10 again, never more", n)
	}
}

func TestPaymentToken_NoWildcardOrigin(t *testing.T) {
	a := newAcq(t)
	recs := []*httptest.ResponseRecorder{
		a.preflight(t, shopOrigin), a.preflight(t, "https://evil.example"), a.preflight(t, "*"),
		a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500)), a.tokenFrom(t, "*", "k2", a.tokenBody(shopID, 3500)),
		a.tokenFrom(t, "", "k3", a.tokenBody(shopID, 3500)),
	}
	for i, rec := range recs {
		if got := rec.Header().Values("Access-Control-Allow-Origin"); len(got) > 1 || (len(got) == 1 && (got[0] == "*" || got[0] == "")) {
			t.Errorf("reply %d: Access-Control-Allow-Origin %q", i, got)
		}
	}
	if got := recs[3].Header().Get("Access-Control-Allow-Origin"); got != shopOrigin {
		t.Errorf("the shop's own call: allow-origin %q, want %q", got, shopOrigin)
	}
	if recs[2].Code != http.StatusForbidden || recs[4].Code != http.StatusForbidden {
		t.Errorf("Origin * got %d and %d, want 403", recs[2].Code, recs[4].Code)
	}
}

func TestPaymentToken_NoCredentialsHeader(t *testing.T) {
	a := newAcq(t)
	for i, rec := range []*httptest.ResponseRecorder{
		a.preflight(t, shopOrigin), a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500)), a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500)),
	} {
		if v := rec.Header().Values("Access-Control-Allow-Credentials"); len(v) != 0 {
			t.Errorf("reply %d carries Access-Control-Allow-Credentials %q", i, v)
		}
	}
}

// The log buffer is scanned for the card's digits after a success, a refusal of each kind and a database failure.
func TestPaymentToken_NoPANInLogs(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a := newAcq(t)
	a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500))
	a.tokenFrom(t, shopOrigin, "k1", a.tokenBody(shopID, 3500))
	a.tokenFrom(t, shopOrigin, "k2", strings.Replace(a.tokenBody(shopID, 3500), "2912", "2913", 1))
	a.tokenFrom(t, shopOrigin, "k3", strings.Replace(a.tokenBody(shopID, 3500), a.card, swapLast(a.card), 1))
	a.tokenFrom(t, shopOrigin, "k4", a.tokenBody("NOSUCHMERCHANT", 3500))
	a.tokenFrom(t, otherOrigin, "k5", a.tokenBody(shopID, 3500))
	a.tokenFrom(t, shopOrigin, "k6", `{"card":{"number":"`+a.card+`"`)
	if _, err := a.db.Owner.Exec(context.Background(), "revoke select on merchants from network_sim_app"); err != nil {
		t.Fatal(err)
	}
	a.tokenFrom(t, "", "k7", a.tokenBody(shopID, 3500))

	logs := buf.String()
	if strings.Count(logs, "path=/v1/acquirer/payment_tokens") != 8 || !strings.Contains(logs, "merchant="+shopID) || !strings.Contains(logs, "status=201") {
		t.Fatalf("want one request line per call naming the path, merchant and status, got:\n%s", logs)
	}
	for _, digits := range []string{a.card, swapLast(a.card), a.card[:12], a.card[4:]} {
		if strings.Contains(logs, digits) {
			t.Errorf("the log holds card digits %s:\n%s", digits, logs)
		}
	}
}
