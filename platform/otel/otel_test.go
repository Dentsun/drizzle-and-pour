package otel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, mp, prop, logger := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator(), slog.Default()
	// Not a full reset: the global delegate stays bound to the first SDK provider set, so later tests
	// in this package must not rely on the global tracer.
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		otel.SetTextMapPropagator(prop)
		slog.SetDefault(logger)
	})
}

func TestSetupExportsTracesAndMetrics(t *testing.T) {
	restoreGlobals(t)
	var mu sync.Mutex
	paths := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		paths[r.URL.Path] = true
		mu.Unlock()
	}))
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)

	ctx := context.Background()
	shutdown, err := Setup(ctx, "otel-test")
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("t").Start(ctx, "op")
	span.End()
	counter, err := otel.Meter("t").Int64Counter("test_total")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(ctx, 1)
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/v1/traces", "/v1/metrics"} {
		if !paths[p] {
			t.Errorf("no POST received on %s; got %v", p, paths)
		}
	}
}

func TestSetupInstallsTraceContextPropagator(t *testing.T) {
	restoreGlobals(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	shutdown, err := Setup(context.Background(), "otel-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	want := map[string]bool{"traceparent": true, "tracestate": true, "baggage": true}
	for _, f := range otel.GetTextMapPropagator().Fields() {
		delete(want, f)
	}
	if len(want) != 0 {
		t.Fatalf("propagator is missing fields %v", want)
	}
}

func logLine(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	slog.New(newLogHandler(&buf)).InfoContext(ctx, "hello", "k", "v")
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v: %s", err, buf.String())
	}
	return got
}

func TestLogHandlerAddsTraceIDs(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()

	got := logLine(t, ctx)
	if got["trace_id"] != span.SpanContext().TraceID().String() || got["span_id"] != span.SpanContext().SpanID().String() {
		t.Fatalf("ids = %v, %v; want %s, %s", got["trace_id"], got["span_id"], span.SpanContext().TraceID(), span.SpanContext().SpanID())
	}
	if got["msg"] != "hello" || got["k"] != "v" {
		t.Fatalf("record lost its content: %v", got)
	}
}

func TestLogHandlerWithoutSpanHasNoTraceIDs(t *testing.T) {
	got := logLine(t, context.Background())
	if _, ok := got["trace_id"]; ok {
		t.Fatalf("unexpected trace_id: %v", got)
	}
	if _, ok := got["span_id"]; ok {
		t.Fatalf("unexpected span_id: %v", got)
	}
}

func TestLogHandlerKeepsTraceIDsThroughWith(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(newLogHandler(&buf)).With("svc", "x")
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()
	logger.InfoContext(ctx, "hello")
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["trace_id"] == nil || got["svc"] != "x" {
		t.Fatalf("got %v", got)
	}
}

func TestLogHandlerPutsTraceIDsInsideOpenGroup(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(newLogHandler(&buf)).WithGroup("g")
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()
	logger.InfoContext(ctx, "hello")
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["trace_id"]; ok {
		t.Fatalf("trace_id is top-level, the documented limit no longer holds: %v", got)
	}
	group, _ := got["g"].(map[string]any)
	if group["trace_id"] != span.SpanContext().TraceID().String() {
		t.Fatalf("trace_id missing from the group: %v", got)
	}
}

func TestTraceparentRoundTrip(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "producer")
	defer span.End()

	header := Traceparent(ctx)
	if header == "" {
		t.Fatal("empty traceparent for a valid span")
	}
	got := trace.SpanContextFromContext(ContextWithTraceparent(context.Background(), header))
	want := span.SpanContext()
	if got.TraceID() != want.TraceID() || got.SpanID() != want.SpanID() || !got.IsRemote() {
		t.Fatalf("round trip gave %v, want remote copy of %v", got, want)
	}
}

func TestTraceparentWithoutSpanIsEmpty(t *testing.T) {
	if got := Traceparent(context.Background()); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestContextWithTraceparentLeavesContextAloneForEmptyOrInvalid(t *testing.T) {
	type key struct{}
	base := context.WithValue(context.Background(), key{}, 1)
	for _, header := range []string{"", "garbage", "00-00000000000000000000000000000000-0000000000000000-01"} {
		ctx := ContextWithTraceparent(base, header)
		if ctx != base {
			t.Errorf("header %q changed the context", header)
		}
	}
}
