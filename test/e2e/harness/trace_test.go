package harness

import (
	"slices"
	"testing"
)

func TestServiceNames_FindsEveryResourceInEitherTempoShape(t *testing.T) {
	// /api/traces/<id> answers with "batches"; /api/v2/traces/<id> wraps "resourceSpans" in "trace". The walk does not
	// care which, so a Tempo upgrade that moves the key does not break the test.
	v1 := `{"batches":[
		{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"card-auth"}}]},"scopeSpans":[]},
		{"resource":{"attributes":[{"key":"telemetry.sdk.name","value":{"stringValue":"opentelemetry"}},{"key":"service.name","value":{"stringValue":"policy"}}]}}]}`
	v2 := `{"trace":{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"ledger"}}]}}]}}`
	if got := serviceNames([]byte(v1)); !slices.Equal(got, []string{"card-auth", "policy"}) {
		t.Errorf("v1 services %v", got)
	}
	if got := serviceNames([]byte(v2)); !slices.Equal(got, []string{"ledger"}) {
		t.Errorf("v2 services %v", got)
	}
	if got := serviceNames([]byte(`not json`)); len(got) != 0 {
		t.Errorf("services %v from a body that is not JSON", got)
	}
}

func TestTraceIDOf(t *testing.T) {
	id, err := TraceIDOf("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if err != nil || id != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("got %q, %v", id, err)
	}
	for _, bad := range []string{"", "00-abc-def-01", "00-ZZf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "garbage"} {
		if _, err := TraceIDOf(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPadTraceID(t *testing.T) {
	short := "abc123"
	want := "00000000000000000000000000abc123"
	if got := padTraceID(short); got != want {
		t.Errorf("padTraceID(%q) = %q, want %q", short, got, want)
	}
	if got := padTraceID(want); got != want {
		t.Errorf("padTraceID of a full ID = %q, want it unchanged", got)
	}
}
