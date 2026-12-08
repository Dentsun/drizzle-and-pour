package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	platformotel "github.com/Dentsun/drizzle-and-pour/platform/otel"
)

func TestNormalizeMCCs(t *testing.T) {
	got, ok := normalizeMCCs([]string{"7995", "5967", "7995"})
	if !ok || strings.Join(got, ",") != "5967,7995" {
		t.Fatalf("= %v, %v, want 5967,7995", got, ok)
	}
	if got, ok := normalizeMCCs(nil); !ok || got == nil || len(got) != 0 {
		t.Fatalf("nil = %#v, %v, want an empty non-nil list", got, ok)
	}
	for _, bad := range [][]string{{"795"}, {"79951"}, {"79a5"}, {""}, {"\u0667\u0669\u0669\u0665"}, make([]string, maxListLen+1)} {
		if _, ok := normalizeMCCs(bad); ok {
			t.Errorf("normalizeMCCs(%q) accepted", bad)
		}
	}
}

func TestNormalizeMerchants(t *testing.T) {
	got, ok := normalizeMerchants([]string{"SHOP3", " ACME ", "SHOP3"})
	if !ok || strings.Join(got, ",") != "ACME,SHOP3" {
		t.Fatalf("= %v, %v, want trimmed, sorted, unique", got, ok)
	}
	for _, bad := range [][]string{{""}, {"   "}, {"0123456789abcdef"}, {"caf\u00e9"}, {"a\tb"}} {
		if _, ok := normalizeMerchants(bad); ok {
			t.Errorf("normalizeMerchants(%q) accepted", bad)
		}
	}
	if _, ok := normalizeMerchants([]string{"0123456789abcde"}); !ok { // exactly DE42's 15
		t.Error("a 15-character merchant ID was refused")
	}
}

func TestValidLimit(t *testing.T) {
	for n, want := range map[int64]bool{0: false, -1: false, 1: true, maxMinor: true, maxMinor + 1: false} {
		if got := validLimit(n); got != want {
			t.Errorf("validLimit(%d) = %v, want %v", n, got, want)
		}
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{"Shopper": true, "": false, "a\u0007b": false, strings.Repeat("a", 100): true, strings.Repeat("a", 101): false, "caf\u00e9 bot": true} {
		if got := validName(name); got != want {
			t.Errorf("validName(%q) = %v, want %v", name, got, want)
		}
	}
}

// Without a span in the request context, outbox rows would carry no traceparent (ADR 0031).
func TestTrace_JoinsAnIncomingTraceAndStartsOneOtherwise(t *testing.T) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	var seen string
	h := trace(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = platformotel.Traceparent(r.Context()) }))

	req := httptest.NewRequest("GET", "/v1/x", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !strings.HasPrefix(seen, "00-4bf92f3577b34da6a3ce929d0e0e4736-") || strings.Contains(seen, "-00f067aa0ba902b7-") {
		t.Fatalf("traceparent = %q, want a child span of the caller's trace", seen)
	}

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/x", nil))
	if len(seen) != 55 || strings.HasPrefix(seen, "00-4bf92f35") {
		t.Fatalf("traceparent = %q, want a new valid trace", seen)
	}
}

// An unauthenticated caller must not start spans or choose the trace the outbox rows of a later call carry.
func TestHandler_DoesNotTraceUnauthenticatedRequests(t *testing.T) {
	prev := otel.GetTracerProvider()
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	s, err := New(nil, nil, nil, bytes.Repeat([]byte("k"), 32), bytes.Repeat([]byte("p"), 32), bytes.Repeat([]byte("w"), 16), clock.System(), Edge{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/v1/cards/"+uuid.NewString(), nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	resp := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized || len(rec.Started()) != 0 {
		t.Fatalf("status %d with %d spans started, want 401 and none", resp.Code, len(rec.Started()))
	}
}

func TestV1Responses_AreNotCacheable(t *testing.T) {
	h := noStore(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest("POST", "/v1/x", nil))
	if got := resp.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestCardExpiry_IsTheIssueMonthThreeYearsOn(t *testing.T) {
	for issued, want := range map[time.Time]string{
		time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC): "2912",
		time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC): "3102", // AddDate would roll to March
		time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC): "2901",
	} {
		if got := cardExpiry(issued); got != want {
			t.Errorf("cardExpiry(%s) = %s, want %s", issued.Format(time.DateOnly), got, want)
		}
	}
}
