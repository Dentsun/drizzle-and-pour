//go:build integration

// Package stack_test checks the Temporal and observability Compose stacks end to end. It needs `make up`
// to be running and skips when Temporal is not reachable. Ports come from the same DRIZZLE_*_PORT
// variables the Compose files read.
package stack_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func addr(t *testing.T, env string, def int) string {
	t.Helper()
	port := def
	if v := os.Getenv(env); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("%s=%q: %v", env, v, err)
		}
		port = p
	}
	return net.JoinHostPort("localhost", strconv.Itoa(port))
}

func getJSON(t *testing.T, rawURL, user, pass string, out any) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("%s: %v: %s", rawURL, err, body)
		}
	}
	return resp.StatusCode
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not true within %s", what, within)
		}
		time.Sleep(time.Second)
	}
}

func Greet(ctx workflow.Context, name string) (string, error) {
	return "hello " + name, nil
}

func TestStack(t *testing.T) {
	temporalAddr := addr(t, "DRIZZLE_TEMPORAL_PORT", 7233)
	conn, err := net.DialTimeout("tcp", temporalAddr, 2*time.Second)
	if err != nil {
		t.Skipf("stack not running (%v): run make up first", err)
	}
	_ = conn.Close()

	promURL := "http://" + addr(t, "DRIZZLE_PROMETHEUS_PORT", 9090)
	tempoURL := "http://" + addr(t, "DRIZZLE_TEMPO_PORT", 3200)
	grafanaURL := "http://" + addr(t, "DRIZZLE_GRAFANA_PORT", 3000)
	otlpAddr := addr(t, "DRIZZLE_OTLP_HTTP_PORT", 4318)
	ctx := context.Background()

	t.Run("workflow runs", func(t *testing.T) {
		c, err := client.Dial(client.Options{HostPort: temporalAddr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		queue := fmt.Sprintf("stack-test-%d", time.Now().UnixNano())
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(Greet)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		defer w.Stop()

		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: queue}, Greet, "pour")
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := run.Get(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if got != "hello pour" {
			t.Fatalf("result %q", got)
		}
		t.Logf("workflow %s ran: %s", run.GetID(), got)
	})

	t.Run("trace reaches Tempo through the collector", func(t *testing.T) {
		exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpoint(otlpAddr), otlptracehttp.WithInsecure())
		if err != nil {
			t.Fatal(err)
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
		_, span := tp.Tracer("stack-test").Start(ctx, "stack-test-span")
		traceID := span.SpanContext().TraceID().String()
		span.End()
		if err := tp.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}

		eventually(t, "trace "+traceID+" in Tempo", 60*time.Second, func() bool {
			return getJSON(t, tempoURL+"/api/traces/"+traceID, "", "", nil) == http.StatusOK
		})
	})

	t.Run("Prometheus scrapes every target", func(t *testing.T) {
		for _, job := range []string{"prometheus", "otel-collector", "otel-services", "tempo", "temporal"} {
			q := url.QueryEscape(fmt.Sprintf(`up{job=%q}==1`, job))
			eventually(t, "up for "+job, 60*time.Second, func() bool {
				var r struct{ Data struct{ Result []any } }
				getJSON(t, promURL+"/api/v1/query?query="+q, "", "", &r)
				return len(r.Data.Result) == 1
			})
		}
	})

	t.Run("Grafana datasources are healthy", func(t *testing.T) {
		for _, uid := range []string{"prometheus", "tempo"} {
			if code := getJSON(t, grafanaURL+"/api/datasources/uid/"+uid+"/health", "admin", "admin", nil); code != http.StatusOK {
				t.Fatalf("datasource %s health: HTTP %d", uid, code)
			}
		}
	})
}
