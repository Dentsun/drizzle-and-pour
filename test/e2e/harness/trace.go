package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var traceparentRE = regexp.MustCompile(`^00-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$`)

// TraceIDOf returns the trace ID of a W3C traceparent header.
func TraceIDOf(traceparent string) (string, error) {
	m := traceparentRE.FindStringSubmatch(traceparent)
	if m == nil {
		return "", fmt.Errorf("not a W3C traceparent: %q", traceparent)
	}
	return m[1], nil
}

// serviceNames lists the distinct service.name resource attributes anywhere in a Tempo trace body, sorted.
func serviceNames(doc []byte) []string {
	var v any
	if json.Unmarshal(doc, &v) != nil {
		return nil
	}
	seen := map[string]bool{}
	collectServiceNames(v, seen)
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// collectServiceNames adds every service.name resource attribute under v to seen, whatever the nesting.
func collectServiceNames(v any, seen map[string]bool) {
	var walk func(any)
	walk = func(n any) {
		switch n := n.(type) {
		case map[string]any:
			if n["key"] == "service.name" {
				if val, ok := n["value"].(map[string]any); ok {
					if s, ok := val["stringValue"].(string); ok {
						seen[s] = true
					}
				}
			}
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		}
	}
	walk(v)
}

func tempoGet(ctx context.Context, rawURL string) (int, []byte) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// FindTrace looks up the trace of a tap in Tempo by the lifecycle ID card-auth puts on its root span, and returns the
// trace ID and the service that started it. It waits for the trace to be ingested.
func (s *Stack) FindTrace(t testing.TB, lifecycleID string) (traceID, rootService string) {
	t.Helper()
	return s.findTrace(t, "a trace for lifecycle "+lifecycleID, fmt.Sprintf(`{ span.lifecycle_id = %q }`, lifecycleID))
}

// FindAuthTrace returns the ID of the trace of the 0100 itself on a lifecycle. FindTrace may return another: a timeout
// reversal on the same lifecycle is a second trace with the same lifecycle_id.
func (s *Stack) FindAuthTrace(t testing.TB, lifecycleID string) string {
	t.Helper()
	traceID, _ := s.findTrace(t, "the 0100 trace for lifecycle "+lifecycleID,
		fmt.Sprintf(`{ span.lifecycle_id = %q && name = "card-auth 0100" }`, lifecycleID))
	return traceID
}

// findTrace waits until a TraceQL search finds a trace and returns the first hit.
func (s *Stack) findTrace(t testing.TB, what, traceQL string) (traceID, rootService string) {
	t.Helper()
	q := url.QueryEscape(traceQL)
	Eventually(t, what+" in Tempo", 90*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, body := tempoGet(ctx, s.TempoURL+"/api/search?limit=5&q="+q)
		var res struct {
			Traces []struct {
				TraceID         string `json:"traceID"`
				RootServiceName string `json:"rootServiceName"`
			} `json:"traces"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &res) != nil || len(res.Traces) == 0 {
			return false
		}
		traceID, rootService = padTraceID(res.Traces[0].TraceID), res.Traces[0].RootServiceName
		return true
	})
	return traceID, rootService
}

// padTraceID restores the leading zeros some Tempo versions trim from search results, so the ID equals the 32-hex one
// in a traceparent header.
func padTraceID(id string) string {
	return strings.Repeat("0", max(0, 32-len(id))) + id
}

// WaitForServices waits until the trace holds spans from every named service and returns the services it holds.
func (s *Stack) WaitForServices(t testing.TB, traceID string, want ...string) []string {
	t.Helper()
	var got []string
	Eventually(t, "spans from "+strings.Join(want, ", ")+" in trace "+traceID, 90*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, body := tempoGet(ctx, s.TempoURL+"/api/traces/"+traceID)
		if status != http.StatusOK {
			return false
		}
		got = serviceNames(body)
		for _, w := range want {
			if !slices.Contains(got, w) {
				return false
			}
		}
		return true
	})
	return got
}
