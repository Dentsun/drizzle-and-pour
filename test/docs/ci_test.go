package docs_test

import (
	"regexp"
	"strings"
	"testing"
)

const workflow = ".github/workflows/ci.yml"

var (
	jobHeader   = regexp.MustCompile(`(?m)^  ([a-z][a-z-]*):[ \t]*$`)
	jobIf       = regexp.MustCompile(`(?m)^    if: (.+)$`)
	jobSoftFail = regexp.MustCompile(`(?m)^    continue-on-error: true[ \t]*$`)
)

// jobBlocks splits the text under `jobs:` into one block per job. The workflow is read as text, so the check needs no YAML library.
func jobBlocks(t *testing.T, text string) map[string]string {
	t.Helper()
	_, after, ok := strings.Cut(text, "\njobs:\n")
	if !ok {
		t.Fatalf("%s has no jobs section", workflow)
	}
	heads := jobHeader.FindAllStringSubmatchIndex(after, -1)
	blocks := map[string]string{}
	for i, h := range heads {
		end := len(after)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		blocks[after[h[2]:h[3]]] = after[h[1]:end]
	}
	return blocks
}

func TestCI_TriggersAndGuardsMatchTheShape(t *testing.T) {
	text := read(t, workflow)
	jobs := jobBlocks(t, text)
	head, _, _ := strings.Cut(text, "\njobs:\n")

	if !regexp.MustCompile(`(?m)^    branches: \[dev, main\]`).MatchString(head) {
		t.Error("pull_request must run for base branches dev and main")
	}
	if !strings.Contains(head, "\n  workflow_dispatch:") {
		t.Error("the workflow must have a workflow_dispatch trigger")
	}
	if !regexp.MustCompile(`(?m)^permissions:\n  contents: read$`).MatchString(head) {
		t.Error("permissions must stay contents: read")
	}
	if strings.Contains(text, "secrets.") {
		t.Error("the workflow must not read a secret")
	}

	for _, name := range []string{"generated", "lint", "test", "integration", "breaking"} {
		if _, ok := jobs[name]; !ok {
			t.Fatalf("job %q is missing; have %d jobs", name, len(jobs))
		}
	}

	// The fast jobs run on every trigger and never start Docker.
	for _, name := range []string{"generated", "lint", "test"} {
		if m := jobIf.FindString(jobs[name]); m != "" {
			t.Errorf("job %s must run on every trigger, found %q", name, strings.TrimSpace(m))
		}
		for _, docker := range []string{"make up", "make test-int", "make test-e2e", "docker compose"} {
			if strings.Contains(jobs[name], docker) {
				t.Errorf("fast job %s runs %q", name, docker)
			}
		}
	}

	// The Docker suites wait for a pull request into main or a manual run.
	integration := jobs["integration"]
	m := jobIf.FindStringSubmatch(integration)
	if m == nil {
		t.Fatal("job integration needs an if: guard")
	}
	for _, want := range []string{"github.base_ref == 'main'", "github.event_name == 'workflow_dispatch'"} {
		if !strings.Contains(m[1], want) {
			t.Errorf("integration guard %q lacks %s", m[1], want)
		}
	}
	for _, want := range []string{"make up", "make test-int"} {
		if !strings.Contains(integration, want) {
			t.Errorf("job integration no longer runs %q", want)
		}
	}

	// buf breaking runs on a pull request into main only and never fails the run.
	if got := strings.Count(text, "buf breaking --against"); got != 1 {
		t.Errorf("buf breaking runs %d times, want once", got)
	}
	breaking := jobs["breaking"]
	if !strings.Contains(breaking, "buf breaking --against") {
		t.Error("buf breaking belongs in job breaking")
	}
	bm := jobIf.FindStringSubmatch(breaking)
	if bm == nil || !strings.Contains(bm[1], "github.base_ref == 'main'") {
		t.Errorf("job breaking must be guarded by the main base, got %v", bm)
	}
	if !jobSoftFail.MatchString(breaking) {
		t.Error("job breaking must set continue-on-error: true")
	}
}

func TestCI_JobBlocksSplitsTheJobsSection(t *testing.T) {
	got := jobBlocks(t, "name: x\njobs:\n  a:\n    if: one\n  b:\n    runs-on: x\n")
	if len(got) != 2 || !strings.Contains(got["a"], "if: one") || strings.Contains(got["b"], "if: one") {
		t.Errorf("unexpected split: %q", got)
	}
}
