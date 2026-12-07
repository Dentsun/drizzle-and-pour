package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

// tracedRequest sends one GET /v1/faults (a route that touches no database) with the given traceparent and returns
// the spans the handler ended.
func tracedRequest(t *testing.T, traceparent string) []sdktrace.ReadOnlySpan {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTracerProvider(prevTP); otel.SetTextMapPropagator(prevProp) })

	clk := clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC))
	s, err := sim.New(nil, clk, nil, sim.Options{AcquirerID: "100001", ReplyTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/faults", nil)
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	w := httptest.NewRecorder()
	New(s, nil, clk).Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", w.Code)
	}
	return rec.Ended()
}

func TestHTTP_TraceparentJoinsTrace(t *testing.T) {
	const traceID, parentID = "0102030000000000000000000000abcd", "0405060000000000"
	spans := tracedRequest(t, "00-"+traceID+"-"+parentID+"-01")
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	sp := spans[0]
	if got := sp.SpanContext().TraceID().String(); got != traceID {
		t.Errorf("trace id %s, want %s", got, traceID)
	}
	if got := sp.Parent().SpanID().String(); got != parentID {
		t.Errorf("parent span id %s, want %s", got, parentID)
	}
	if sp.SpanKind() != oteltrace.SpanKindServer {
		t.Errorf("span kind %v, want server", sp.SpanKind())
	}
	if want := "GET /v1/faults"; sp.Name() != want {
		t.Errorf("span name %q, want the route %q", sp.Name(), want)
	}
}

func TestHTTP_NoTraceparent_NewRoot(t *testing.T) {
	spans := tracedRequest(t, "")
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	if !spans[0].SpanContext().TraceID().IsValid() || spans[0].Parent().IsValid() {
		t.Errorf("want a new root span, got parent %v", spans[0].Parent())
	}
}
