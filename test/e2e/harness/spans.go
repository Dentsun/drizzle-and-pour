package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// Span is one span of a Tempo trace. IDs are opaque: compare them, never decode them.
type Span struct {
	Service, Name, ID, ParentID string
	Start, End                  time.Time
	Error                       bool
}

// Duration is how long the span lasted.
func (s Span) Duration() time.Duration { return s.End.Sub(s.Start) }

// TraceSpans polls Tempo for a trace until ready holds for its spans, and returns them. The services' batch exporters
// flush at different times, so a trace that exists is not yet a complete one: ready decides.
func (s *Stack) TraceSpans(t testing.TB, traceID string, ready func([]Span) bool) []Span {
	t.Helper()
	var spans []Span
	Eventually(t, "a complete trace "+traceID+" in Tempo", 90*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, body := tempoGet(ctx, s.TempoURL+"/api/traces/"+traceID)
		if status != http.StatusOK {
			return false
		}
		spans = parseSpans(body)
		return ready(spans)
	})
	return spans
}

// parseSpans reads the spans of a Tempo trace body in either shape ("batches", or "resourceSpans" under "trace"),
// taking each span's service from the service.name of the resource it sits under.
func parseSpans(doc []byte) []Span {
	d := json.NewDecoder(bytes.NewReader(doc))
	d.UseNumber() // nanosecond times overflow a float64's precision
	var v any
	if d.Decode(&v) != nil {
		return nil
	}
	var out []Span
	var walk func(n any, service string)
	walk = func(n any, service string) {
		switch n := n.(type) {
		case map[string]any:
			if id, ok := n["spanId"].(string); ok {
				out = append(out, spanOf(n, id, service))
				return
			}
			if r, ok := n["resource"]; ok {
				seen := map[string]bool{}
				collectServiceNames(r, seen)
				for s := range seen {
					service = s
				}
			}
			for _, c := range n {
				walk(c, service)
			}
		case []any:
			for _, c := range n {
				walk(c, service)
			}
		}
	}
	walk(v, "")
	return out
}

func spanOf(n map[string]any, id, service string) Span {
	s := Span{Service: service, ID: id, Start: unixNano(n["startTimeUnixNano"]), End: unixNano(n["endTimeUnixNano"])}
	s.Name, _ = n["name"].(string)
	s.ParentID, _ = n["parentSpanId"].(string)
	if st, ok := n["status"].(map[string]any); ok {
		code := fmt.Sprint(st["code"])
		s.Error = code == "STATUS_CODE_ERROR" || code == "2"
	}
	return s
}

// unixNano reads a time Tempo sends as a decimal string or a JSON number.
func unixNano(v any) time.Time {
	ns, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
	return time.Unix(0, ns)
}

// Excess is how much longer d took than its baseline, never below zero.
func Excess(d, baseline time.Duration) time.Duration { return max(0, d-baseline) }

// Residual is the part of parent no child accounts for.
func Residual(parent Span, children []Span) time.Duration {
	r := parent.Duration()
	for _, c := range children {
		r -= c.Duration()
	}
	return r
}
