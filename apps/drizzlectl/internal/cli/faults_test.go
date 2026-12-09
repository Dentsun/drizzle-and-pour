package cli

import (
	"strings"
	"testing"
)

func TestFaults_PutsTheSwitchesAsGivenAndPrintsThem(t *testing.T) {
	e := newEnv(t)
	if code := e.run("faults", `{"duplicate_messages":true,"slow_replies_ms":250}`); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	puts := e.calls("PUT", "/v1/faults")
	if len(puts) != 1 || puts[0].body["duplicate_messages"] != true || puts[0].body["slow_replies_ms"] != float64(250) {
		t.Fatalf("PUT /v1/faults %+v, want the body as given", puts)
	}
	if !strings.Contains(e.out.String(), `"duplicate_messages":true`) {
		t.Errorf("output %q, want the switches network-sim answered", e.out.String())
	}

	if code := e.run("faults"); code != 0 || len(e.calls("GET", "/v1/faults")) != 1 || !strings.Contains(e.out.String(), `"slow_replies_ms":250`) {
		t.Errorf("faults with no argument: exit %d, output %q, want the current switches read with a GET", code, e.out.String())
	}
}

func TestFaults_RefusesABodyThatIsNotJSONBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	if code := e.run("faults", "duplicate_messages"); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if n := len(e.calls("PUT", "/v1/faults")); n != 0 {
		t.Errorf("%d PUTs, want none", n)
	}
}
