package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// listed parses `scenario list` output: one "name kind [target]" line per scenario.
func listed(t *testing.T, out string) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			t.Fatalf("list line %q, want a name and a kind", line)
		}
		if _, dup := got[f[0]]; dup {
			t.Errorf("scenario %q is listed twice", f[0])
		}
		got[f[0]] = f[1:]
	}
	return got
}

func TestScenarioList_ShowsEveryScenarioOnce(t *testing.T) {
	e := newEnv(t)
	if code := e.run("scenario", "list"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	got := listed(t, e.out.String())
	if len(got) != len(scenarios) {
		t.Errorf("%d names listed, the registry holds %d", len(got), len(scenarios))
	}
	cli := 0
	for _, line := range got {
		if line[0] == kindCLI {
			cli++
		}
	}
	if len(got) != 22 || cli != 17 {
		t.Errorf("%d scenarios listed, %d of them commands; want 22, 17 of them commands", len(got), cli)
	}
	for _, s := range scenarios {
		line, ok := got[s.Name]
		switch {
		case !ok:
			t.Errorf("%s is not listed", s.Name)
		case line[0] != s.Kind || (s.Kind == kindMake) != (len(line) > 1):
			t.Errorf("%s listed as %v, want kind %s%s", s.Name, line, s.Kind, map[bool]string{true: " and its target", false: ""}[s.Kind == kindMake])
		}
	}
	for _, name := range []string{"approved-tap", "decline-matrix", "duplicate-request", "race-last-funds", "reversal", "one-trace", "crash-safety"} {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is missing from the list", name)
		}
	}
	if len(e.requests) != 0 {
		t.Errorf("%d requests, want listing to touch no service", len(e.requests))
	}
}

func TestScenarioList_MakeTargetsExist(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
	paths, _ := filepath.Glob(filepath.Join(root, "make", "*.mk"))
	paths = append(paths, filepath.Join(root, "Makefile"))
	rule := regexp.MustCompile(`(?m)^([a-z][a-z0-9-]*(?: [a-z][a-z0-9-]*)*)[ \t]*:(?:[^=]|$)`)
	have := map[string]bool{}
	for _, p := range paths {
		b, err := os.ReadFile(p) //nolint:gosec // G304: the repo's own Makefile and make/*.mk
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range rule.FindAllStringSubmatch(string(b), -1) {
			for _, name := range strings.Fields(m[1]) {
				have[name] = true
			}
		}
	}
	if !have["lint"] || !have["test-e2e"] {
		t.Fatalf("the Makefile parse found %d targets and missed lint or test-e2e", len(have))
	}
	makes := 0
	for _, s := range scenarios {
		if s.Kind != kindMake {
			continue
		}
		makes++
		if !have[s.Target] {
			t.Errorf("%s names make target %q, which no Makefile defines", s.Name, s.Target)
		}
	}
	if makes == 0 {
		t.Error("no scenario names a make target")
	}
}

func TestScenario_UnknownNameListsTheLiveOnes(t *testing.T) {
	e := newEnv(t)
	if code := e.run("scenario", "nope"); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	for _, s := range scenarios {
		if !strings.Contains(e.err.String(), s.Name) {
			t.Errorf("stderr %q does not name %s", e.err.String(), s.Name)
		}
	}
}

func TestScenario_MakeNameSendsNothingAndNamesItsTarget(t *testing.T) {
	e := newEnv(t)
	for _, s := range scenarios {
		if s.Kind != kindMake {
			continue
		}
		e.err.Reset()
		if code := e.run("scenario", s.Name); code != 2 || !strings.Contains(e.err.String(), "make "+s.Target) {
			t.Errorf("%s: exit %d, stderr %q, want exit 2 naming `make %s`", s.Name, code, e.err.String(), s.Target)
		}
	}
	if len(e.requests) != 0 {
		t.Errorf("%d requests, want a refusal before any request", len(e.requests))
	}
}
