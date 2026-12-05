package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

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

func TestValidAgentName(t *testing.T) {
	for name, want := range map[string]bool{"Shopper": true, "": false, "a\u0007b": false, strings.Repeat("a", 100): true, strings.Repeat("a", 101): false, "caf\u00e9 bot": true} {
		if got := validAgentName(name); got != want {
			t.Errorf("validAgentName(%q) = %v, want %v", name, got, want)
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
