package harness

import (
	"testing"
	"time"
)

func TestParseSpans_EitherTempoShape(t *testing.T) {
	// /api/traces/<id> answers with "batches" (string times, enum status); /api/v2/traces/<id> wraps "resourceSpans" in
	// "trace" and older Tempo used "instrumentationLibrarySpans" and numeric codes. IDs are opaque base64 strings.
	v1 := `{"batches":[
		{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"card-auth"}}]},
		 "scopeSpans":[{"scope":{"name":"x"},"spans":[
			{"traceId":"dA==","spanId":"AQ==","name":"card-auth 0100","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000080000000"},
			{"traceId":"dA==","spanId":"Ag==","parentSpanId":"AQ==","name":"drizzle.policy.v1.PolicyService/Authorize","startTimeUnixNano":"1700000000001000000","endTimeUnixNano":"1700000000021000000","status":{"code":"STATUS_CODE_ERROR"}}]}]},
		{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"policy"}}]},
		 "scopeSpans":[{"spans":[
			{"spanId":"Aw==","parentSpanId":"Ag==","name":"pg ReserveDaily","startTimeUnixNano":"1700000000002000000","endTimeUnixNano":"1700000000003500000","status":{}}]}]}]}`
	v2 := `{"trace":{"resourceSpans":[
		{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"ledger"}}]},
		 "instrumentationLibrarySpans":[{"spans":[
			{"spanId":"BA==","parentSpanId":"","name":"pg.acquire","startTimeUnixNano":1700000000000000000,"endTimeUnixNano":1700000000000000123,"status":{"code":2}}]}]}]}}`

	base := time.Unix(0, 1700000000000000000)
	got := parseSpans([]byte(v1))
	want := []Span{
		{Service: "card-auth", Name: "card-auth 0100", ID: "AQ==", Start: base, End: base.Add(80 * time.Millisecond)},
		{Service: "card-auth", Name: "drizzle.policy.v1.PolicyService/Authorize", ID: "Ag==", ParentID: "AQ==", Start: base.Add(time.Millisecond), End: base.Add(21 * time.Millisecond), Error: true},
		{Service: "policy", Name: "pg ReserveDaily", ID: "Aw==", ParentID: "Ag==", Start: base.Add(2 * time.Millisecond), End: base.Add(3500 * time.Microsecond)},
	}
	if len(got) != len(want) {
		t.Fatalf("v1: %d spans %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if !got[i].Start.Equal(want[i].Start) || !got[i].End.Equal(want[i].End) {
			t.Errorf("v1 span %d times %s..%s, want %s..%s", i, got[i].Start, got[i].End, want[i].Start, want[i].End)
		}
		got[i].Start, got[i].End, want[i].Start, want[i].End = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if got[i] != want[i] {
			t.Errorf("v1 span %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	got = parseSpans([]byte(v2))
	if len(got) != 1 || got[0].Service != "ledger" || got[0].Name != "pg.acquire" || got[0].ParentID != "" || !got[0].Error ||
		got[0].Duration() != 123*time.Nanosecond {
		t.Errorf("v2 spans %+v, want one errored ledger pg.acquire of 123ns with no parent", got)
	}
	if got := parseSpans([]byte(`not json`)); len(got) != 0 {
		t.Errorf("spans %v from a body that is not JSON", got)
	}
}

func TestExcessAndResidual(t *testing.T) {
	ms := time.Millisecond
	if got := Excess(3*ms, 5*ms); got != 0 {
		t.Errorf("excess below the baseline = %s, want 0", got)
	}
	if got := Excess(12*ms, 2*ms); got != 10*ms {
		t.Errorf("excess = %s, want 10ms", got)
	}
	at := func(from, to int) Span {
		return Span{Start: time.Unix(0, 0).Add(time.Duration(from) * ms), End: time.Unix(0, 0).Add(time.Duration(to) * ms)}
	}
	parent := at(0, 10)
	if got := Residual(parent, []Span{at(0, 4), at(4, 10)}); got != 0 {
		t.Errorf("residual of a parent its children fill = %s, want 0", got)
	}
	if got := Residual(parent, []Span{at(1, 4), at(5, 9)}); got != 3*ms {
		t.Errorf("residual = %s, want 3ms", got)
	}
}
