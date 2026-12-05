//go:build integration

// Package stack_test checks the Temporal and observability Compose stacks end to end. It needs `make up`
// to be running. When Temporal is not reachable the test skips, or fails if the CI variable is set, so a
// CI job that forgot to start the stack cannot pass silently. Ports and the Grafana admin password come
// from the same DRIZZLE_* variables the Compose files read.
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

	platotel "github.com/Dentsun/drizzle-and-pour/platform/otel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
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

// getJSON returns the HTTP status, or 0 on a transport error so that eventually keeps polling while a
// service is still starting.
func getJSON(ctx context.Context, t *testing.T, rawURL, user, pass string, out any) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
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
		if os.Getenv("CI") != "" {
			t.Fatalf("stack not running (%v): the CI job must start it first", err)
		}
		t.Skipf("stack not running (%v): run make up first", err)
	}
	_ = conn.Close()

	promURL := "http://" + addr(t, "DRIZZLE_PROMETHEUS_PORT", 9090)
	tempoURL := "http://" + addr(t, "DRIZZLE_TEMPO_PORT", 3200)
	grafanaURL := "http://" + addr(t, "DRIZZLE_GRAFANA_PORT", 3000)
	otlpAddr := addr(t, "DRIZZLE_OTLP_HTTP_PORT", 4318)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	grafanaPass := os.Getenv("DRIZZLE_GRAFANA_ADMIN_PASSWORD")
	if grafanaPass == "" {
		grafanaPass = "admin"
	}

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

	t.Run("trace and metric reach Tempo and Prometheus through the collector", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+otlpAddr)
		shutdown, err := platotel.Setup(ctx, "stack-test")
		if err != nil {
			t.Fatal(err)
		}
		_, span := otel.Tracer("stack-test").Start(ctx, "stack-test-span")
		traceID := span.SpanContext().TraceID().String()
		span.End()
		// The run label keeps a series left by an earlier run from satisfying the query.
		run := strconv.FormatInt(time.Now().UnixNano(), 10)
		counter, err := otel.Meter("stack-test").Int64Counter("stack_test_events")
		if err != nil {
			t.Fatal(err)
		}
		counter.Add(ctx, 1, metric.WithAttributes(attribute.String("run", run)))
		if err := shutdown(ctx); err != nil {
			t.Fatal(err)
		}

		eventually(t, "trace "+traceID+" in Tempo", 60*time.Second, func() bool {
			return getJSON(ctx, t, tempoURL+"/api/traces/"+traceID, "", "", nil) == http.StatusOK
		})
		// The Collector's Prometheus exporter appends _total to monotonic counters.
		q := url.QueryEscape(fmt.Sprintf(`{__name__=~"stack_test_events(_total)?",run=%q}`, run))
		eventually(t, "counter in Prometheus", 60*time.Second, func() bool {
			var r struct{ Data struct{ Result []any } }
			getJSON(ctx, t, promURL+"/api/v1/query?query="+q, "", "", &r)
			return len(r.Data.Result) == 1
		})
	})

	t.Run("Prometheus scrapes every target", func(t *testing.T) {
		for _, job := range []string{"prometheus", "otel-collector", "otel-services", "tempo", "temporal"} {
			q := url.QueryEscape(fmt.Sprintf(`up{job=%q}==1`, job))
			eventually(t, "up for "+job, 60*time.Second, func() bool {
				var r struct{ Data struct{ Result []any } }
				getJSON(ctx, t, promURL+"/api/v1/query?query="+q, "", "", &r)
				return len(r.Data.Result) == 1
			})
		}
	})

	t.Run("Grafana datasources are healthy", func(t *testing.T) {
		for _, uid := range []string{"prometheus", "tempo"} {
			eventually(t, "datasource "+uid+" healthy", 60*time.Second, func() bool {
				return getJSON(ctx, t, grafanaURL+"/api/datasources/uid/"+uid+"/health", "admin", grafanaPass, nil) == http.StatusOK
			})
		}
	})
}
