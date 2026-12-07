// Package demo tests scripts/demo.sh against a stand-in for drizzlectl, so the story's order, its checks and its re-run
// behaviour are tested without a stack.
package demo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type run struct {
	t      *testing.T
	dir    string
	script string
	extra  []string
}

func newRun(t *testing.T) *run {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on PATH")
	}
	script, err := filepath.Abs("../../../scripts/demo.sh")
	if err != nil {
		t.Fatal(err)
	}
	return &run{t: t, dir: t.TempDir(), script: script}
}

// once runs the script once and returns its output and error.
func (r *run) once() (string, error) {
	r.t.Helper()
	fake, err := filepath.Abs("testdata/fakectl.sh")
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("sh", r.script) //nolint:gosec // the repository's own script
	cmd.Env = append(os.Environ(), "FAKE_DIR="+r.dir, "DRIZZLE_CTL="+fake, "DRIZZLE_DEMO_STATE="+filepath.Join(r.dir, "state", "ada.env"))
	cmd.Env = append(cmd.Env, r.extra...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *run) calls(prefix string) int {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.dir, "log")) //nolint:gosec // a path under t.TempDir()
	if err != nil {
		r.t.Fatal(err)
	}
	n := 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func TestDemoScript_TellsTheStoryInOrder(t *testing.T) {
	r := newRun(t)
	out, err := r.once()
	if err != nil {
		t.Fatalf("exit: %v\n%s", err, out)
	}
	last := -1
	for _, want := range []string{"sign up Ada", "issue Ada a card", "bank sends", "treasury can pay", "$4.50 coffee", "three declines", "three more times", "clears the coffee", "close the day", "Ada's account", "grafana", "temporal ui"} {
		i := strings.Index(out, want)
		if i < last {
			t.Errorf("%q is missing or out of order in:\n%s", want, out)
		}
		last = max(last, i)
	}
	for prefix, want := range map[string]int{"card issue": 1, "fund --via ach": 1, "treasury topup": 1, "capture": 1, "close-day": 1, "card update": 1} {
		if got := r.calls(prefix); got != want {
			t.Errorf("%d calls of %q, want %d", got, prefix, want)
		}
	}
}

func TestDemoScript_SecondRunChangesNothing(t *testing.T) {
	r := newRun(t)
	for i := range 2 {
		if out, err := r.once(); err != nil {
			t.Fatalf("run %d: %v\n%s", i+1, err, out)
		}
	}
	for prefix, want := range map[string]int{"card issue": 1, "treasury topup": 1, "capture": 1, "close-day": 1} {
		if got := r.calls(prefix); got != want {
			t.Errorf("%d calls of %q over two runs, want %d: a re-run must not repeat it", got, prefix, want)
		}
	}
	// The mutating taps carry keys derived from the card, so the repeat is the stored answer, not a second purchase.
	raw, _ := os.ReadFile(filepath.Join(r.dir, "log")) //nolint:gosec // a path under t.TempDir()
	if n := strings.Count(string(raw), "--key coffee-card-1"); n != 8 {
		t.Errorf("%d coffee taps with the card's key over two runs, want 8 (four a run)", n)
	}
}

func TestDemoScript_NewDatabase_StartsTheStoryOver(t *testing.T) {
	r := newRun(t)
	if out, err := r.once(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r.extra = []string{"FAKE_CUSTOMER=c2"} // make down, then make demo: the account ID is derived from the email and comes back the same, the customer is new
	if out, err := r.once(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if r.calls("card issue") != 2 || r.calls("close-day") != 2 {
		t.Errorf("%d cards and %d closes for two databases, want a card and a close each", r.calls("card issue"), r.calls("close-day"))
	}
}

func TestDemoScript_SignUpRefused_SaysToStartClean(t *testing.T) {
	r := newRun(t)
	r.extra = []string{"FAKE_REFUSE_SIGNUP=1"}
	out, err := r.once()
	if err == nil || !strings.Contains(out, "make down") {
		t.Errorf("err %v, output %q; want a failure that says to run make down", err, out)
	}
	if r.calls("card issue") != 0 {
		t.Error("a card was issued after the sign-up failed")
	}
}

func TestDemoScript_DayNotSettled_Fails(t *testing.T) {
	r := newRun(t)
	r.extra = []string{"FAKE_DAY_STATUS=blocked"}
	if out, err := r.once(); err == nil || !strings.Contains(out, "did not settle") {
		t.Errorf("err %v, output %q; want a failure when the day does not settle", err, out)
	}
	if _, err := r.once(); err == nil {
		t.Error("the next run skipped the close of a day that never settled")
	}
}

// The story is drizzlectl's alone: Make brings the stack up, and no step reaches a service by another route.
func TestDemoScript_CallsOnlyDrizzlectl(t *testing.T) {
	raw, err := os.ReadFile("../../../scripts/demo.sh")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		first, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch first {
		case "curl", "wget", "docker", "make", "psql", "cast", "kubectl":
			t.Errorf("scripts/demo.sh runs %s: %s", first, line)
		}
	}
}
