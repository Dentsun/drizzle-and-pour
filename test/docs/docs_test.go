// Package docs_test checks the committed documentation against the tree: no citation of the private spec (ADR 0003),
// every `make` target a README names exists, every DRIZZLE_ variable a README names is read by code, and every test the
// scenario list and the demo script name exists.
package docs_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const root = "../.."

// tracked lists the files Git would commit: tracked, or new and not ignored. A test run outside a checkout skips.
func tracked(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-co", "--exclude-standard").Output()
	if err != nil {
		t.Skipf("git ls-files: %v", err)
	}
	var files []string
	for _, f := range strings.Split(string(out), "\n") {
		if f = strings.TrimSpace(f); f != "" {
			if _, err := os.Stat(filepath.Join(root, f)); err == nil {
				files = append(files, f)
			}
		}
	}
	return files
}

func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // a path from git ls-files or a fixed name
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// readmes are the files that promise a reader something runnable: every README and the five pages under docs/ that
// carry commands.
func readmes(files []string) []string {
	var out []string
	for _, f := range files {
		switch {
		case filepath.Base(f) == "README.md", f == "docs/hosting.md", f == "docs/demo-script.md", f == "docs/scenarios.md", f == "docs/reference.md", f == "docs/development.md":
			out = append(out, f)
		}
	}
	return out
}

var (
	// Scenario and decision IDs are a letter and a number standing alone; a letter after a dash, a percent sign or a
	// quote is a flag, a URL escape or a sample value.
	// shortcut: any standalone A or D with one or two digits (n>=1) counts, so a table column named D1 would be flagged; reword it or narrow the pattern then.
	idPattern = regexp.MustCompile(`(?:^|[^\w%"'.-])([AD])(\d{1,2})\b`)
	reqID     = regexp.MustCompile(`\bN?FR-[A-Z0-9]+`)
	specNote  = regexp.MustCompile(`(?i)\bspec(?:ification)?\b[^\n]{0,12}(?:section|§)\s*\d|\bsection \d+ of the (?:spec|PRD)\b|§\s*\d`)
)

func citation(line string) string {
	if m := reqID.FindString(line); m != "" {
		return m
	}
	if m := specNote.FindString(line); m != "" {
		return m
	}
	for _, m := range idPattern.FindAllStringSubmatch(line, -1) {
		n, _ := strconv.Atoi(m[2])
		if n >= 1 {
			return m[1] + m[2]
		}
	}
	return ""
}

func TestDocs_NoSpecCitations(t *testing.T) {
	for _, f := range tracked(t) {
		// This package holds sample citations for the pattern's own test.
		if (!strings.HasSuffix(f, ".md") && !strings.HasSuffix(f, ".go")) || strings.HasPrefix(f, "test/docs/") {
			continue
		}
		for i, line := range strings.Split(read(t, f), "\n") {
			if c := citation(line); c != "" {
				t.Errorf("%s:%d cites %q: the spec is private, so say what the rule is instead", f, i+1, c)
			}
		}
	}
}

func TestDocs_CitationPatternCatchesIDs(t *testing.T) {
	for _, line := range []string{"scenario A19 passes", "decision D25", "see FR-ACC-4", "NFR-3", "the spec's section 14", "§ 17"} {
		if citation(line) == "" {
			t.Errorf("%q is a citation and was not caught", line)
		}
	}
	for _, line := range []string{"INV-5 holds", "grep -A12 x", `"approval_code":"A1"`, "%C3%A9", "ADR 0042"} {
		if c := citation(line); c != "" {
			t.Errorf("%q is not a citation, caught %q", line, c)
		}
	}
}

var (
	makeCall   = regexp.MustCompile("(?:`|^[ \t]*(?:\\$ )?)(?:[A-Z_][A-Z0-9_]*=\\S* )*make ([a-z][a-z0-9-]*)")
	makeRule   = regexp.MustCompile(`(?m)^([a-z][a-z0-9-]*(?: [a-z][a-z0-9-]*)*)[ \t]*:(?:[^=]|$)`)
	makefiles  = []string{"Makefile"}
	targetsDir = "make"
	// siblingTargets are Allowance's and Shop3's, which only the VM install README names.
	siblingTargets = map[string]bool{"images": true, "image": true}
	siblingReadme  = "deploy/hosted/install/README.md"
)

func targets(t *testing.T) map[string]bool {
	t.Helper()
	paths := append([]string{}, makefiles...)
	mks, _ := filepath.Glob(filepath.Join(root, targetsDir, "*.mk"))
	for _, p := range mks {
		rel, _ := filepath.Rel(root, p)
		paths = append(paths, filepath.ToSlash(rel))
	}
	have := map[string]bool{}
	for _, p := range paths {
		for _, m := range makeRule.FindAllStringSubmatch(read(t, p), -1) {
			for _, name := range strings.Fields(m[1]) {
				have[name] = true
			}
		}
	}
	return have
}

func TestDocs_MakeCallPatternMatches(t *testing.T) {
	for line, want := range map[string]string{"make nosuchtarget": "nosuchtarget", "STACKS=x make up": "up", "`make hosted-check`": "hosted-check", "$ make lint": "lint"} {
		m := makeCall.FindStringSubmatch(line)
		if m == nil || m[1] != want {
			t.Errorf("%q: got %v, want target %q", line, m, want)
		}
	}
	if m := makeCall.FindStringSubmatch("makefile notes"); m != nil {
		t.Errorf("prose starting with make matched %v", m)
	}
}

func TestDocs_MakeTargetsExist(t *testing.T) {
	have := targets(t)
	if !have["lint"] || !have["hosted-check"] {
		t.Fatalf("the Makefile parse found %d targets and missed lint or hosted-check", len(have))
	}
	for _, f := range readmes(tracked(t)) {
		for i, line := range strings.Split(read(t, f), "\n") {
			for _, m := range makeCall.FindAllStringSubmatch(line, -1) {
				if !have[m[1]] && (f != siblingReadme || !siblingTargets[m[1]]) {
					t.Errorf("%s:%d names `make %s`, which no Makefile defines", f, i+1, m[1])
				}
			}
		}
	}
}

var (
	envName = regexp.MustCompile(`\bDRIZZLE_[A-Z][A-Z0-9_]*`)
	// composeRead is a Compose interpolation; a manifest that only sets a variable does not read it.
	composeRead = regexp.MustCompile(`\$\{(DRIZZLE_[A-Z][A-Z0-9_]*)`)
	goLiteral   = regexp.MustCompile(`"(DRIZZLE_[A-Z0-9_]*|_[A-Z][A-Z0-9_]+)"`)
)

// envRead returns the variable names code reads: whole names in Go string literals, shell scripts, Makefiles, Compose interpolations and the browser tests, and the
// prefix and suffix halves a Go call joins (crashpoint.Load("DRIZZLE_POUR", ...) reads <prefix>_CRASH_POINT).
func envRead(t *testing.T, files []string) (whole map[string]bool, prefixes, suffixes []string) {
	t.Helper()
	whole = map[string]bool{}
	for _, f := range files {
		ext := filepath.Ext(f)
		switch {
		case ext == ".go" && !strings.HasSuffix(f, "_test.go"):
			for _, m := range goLiteral.FindAllStringSubmatch(read(t, f), -1) {
				switch {
				case strings.HasPrefix(m[1], "_"):
					suffixes = append(suffixes, m[1])
				default:
					whole[m[1]] = true
					prefixes = append(prefixes, m[1])
				}
			}
		case ext == ".yml", ext == ".yaml":
			for _, m := range composeRead.FindAllStringSubmatch(read(t, f), -1) {
				whole[m[1]] = true
			}
		// shortcut: any mention counts as a read, comments included; tighten if a stale variable slips through.
		case ext == ".sh", ext == ".mk", f == "Makefile", ext == ".templ", ext == ".ts", ext == ".js":
			for _, m := range envName.FindAllString(read(t, f), -1) {
				whole[m] = true
			}
		}
	}
	return whole, prefixes, suffixes
}

func TestDocs_EnvVarsDocumentedExist(t *testing.T) {
	files := tracked(t)
	whole, prefixes, suffixes := envRead(t, files)
	if !whole["DRIZZLE_POUR_ADDR"] {
		t.Fatalf("found %d variables in code and not DRIZZLE_POUR_ADDR", len(whole))
	}
	joined := func(name string) bool {
		for _, s := range suffixes {
			if p, ok := strings.CutSuffix(name, s); ok && contains(prefixes, p) {
				return true
			}
		}
		return false
	}
	missing := map[string][]string{}
	for _, f := range readmes(files) {
		for _, name := range envName.FindAllString(read(t, f), -1) {
			if strings.HasSuffix(name, "_") || whole[name] || joined(name) {
				continue
			}
			missing[name] = append(missing[name], f)
		}
	}
	var names []string
	for n := range missing {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Errorf("%s is named in %v and no code reads it", n, missing[n])
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

var testName = regexp.MustCompile("`(Test[A-Za-z0-9_]+)`")

func TestDocs_NamedTestsExist(t *testing.T) {
	files := tracked(t)
	declared := map[string]bool{}
	decl := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			for _, m := range decl.FindAllStringSubmatch(read(t, f), -1) {
				declared[m[1]] = true
			}
		}
	}
	for _, page := range []string{"docs/scenarios.md", "docs/demo-script.md"} {
		text := read(t, page)
		names := testName.FindAllStringSubmatch(text, -1)
		if len(names) == 0 {
			t.Errorf("%s names no test", page)
		}
		for _, m := range names {
			if !declared[m[1]] {
				t.Errorf("%s names %s, which no test file declares", page, m[1])
			}
		}
	}
	rows := 0
	for _, line := range strings.Split(read(t, "docs/scenarios.md"), "\n") {
		if strings.HasPrefix(line, "| ") && testName.MatchString(line) {
			rows++
		}
	}
	// 22 is the scenario count in docs/scenarios.md; raise it when a scenario is added.
	if rows < 22 {
		t.Errorf("docs/scenarios.md lists %d scenarios with a test, want all 22", rows)
	}
}
