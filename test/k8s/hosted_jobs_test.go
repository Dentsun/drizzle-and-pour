package k8s_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The nightly jobs (deploy/hosted/jobs) checked without a cluster: the reset script refuses without the confirm value
// and drops only the databases the Postgres init script creates, and both overlays run the two CronJobs. The k3d-tagged
// tests beside this file run them on a cluster.

const (
	resetScript  = "../../deploy/hosted/jobs/reset.sh"
	databasesSQL = "../../deploy/compose/postgres/init/01-databases.sql"
)

var createDatabase = regexp.MustCompile(`(?m)^CREATE DATABASE ([a-z_][a-z0-9_]*);\s*$`)

// demoDatabases are the databases the init script creates, read the way a reader of that file would.
func demoDatabases(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(databasesSQL)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range createDatabase.FindAllStringSubmatch(string(raw), -1) {
		names = append(names, m[1])
	}
	if len(names) == 0 {
		t.Fatal("the init script creates no database")
	}
	slices.Sort(names)
	return names
}

// runReset runs one step of reset.sh with stub psql, curl and temporal on PATH, each appending its arguments and
// stdin to a log, and returns that log and the script's error.
func runReset(t *testing.T, step string, env ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	dir := filepath.ToSlash(t.TempDir())
	log := dir + "/calls.log"
	for _, tool := range []string{"psql", "curl", "temporal"} {
		stub := "#!/bin/sh\n{ echo \"" + tool + " $*\"; cat; } >>'" + log + "'\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(stub), 0o755); err != nil { //nolint:gosec // a stub in the test's temp directory
			t.Fatal(err)
		}
	}
	sql, err := filepath.Abs(databasesSQL)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", resetScript, step) //nolint:gosec // the repository's script and a step name from the test
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DRIZZLE_DEMO_PSQL=sh "+dir+"/psql", "DRIZZLE_DEMO_DATABASES_SQL="+filepath.ToSlash(sql),
		"DRIZZLE_DEMO_WAIT_TRIES=1", "DRIZZLE_DEMO_RESET_CONFIRM=", "DRIZZLE_DEMO_RESET_EXPECT=")
	cmd.Env = append(cmd.Env, env...)
	out, runErr := cmd.CombinedOutput()
	calls, _ := os.ReadFile(log) //nolint:gosec // the test's own temp directory
	if runErr != nil {
		t.Logf("reset.sh %s: %s", step, out)
	}
	return string(calls), runErr
}

func TestResetScript_RefusesWithoutConfirm(t *testing.T) {
	cases := map[string][]string{
		"no confirm":     {"DRIZZLE_DEMO_RESET_EXPECT=drizzle-demo"},
		"wrong confirm":  {"DRIZZLE_DEMO_RESET_EXPECT=drizzle-demo", "DRIZZLE_DEMO_RESET_CONFIRM=drizzle-dem"},
		"no expectation": {"DRIZZLE_DEMO_RESET_CONFIRM=drizzle-demo"},
		"both empty":     nil,
	}
	for name, env := range cases {
		for _, step := range []string{"stop", "scale-down", "databases", "temporal", "start"} {
			calls, err := runReset(t, step, env...)
			if err == nil {
				t.Errorf("%s: reset.sh %s succeeded", name, step)
			}
			if calls != "" {
				t.Errorf("%s: reset.sh %s called a tool before refusing:\n%s", name, step, calls)
			}
		}
	}
}

func TestResetScript_DropsOnlyDemoDatabases(t *testing.T) {
	calls, err := runReset(t, "databases", "DRIZZLE_DEMO_RESET_EXPECT=drizzle-demo", "DRIZZLE_DEMO_RESET_CONFIRM=drizzle-demo")
	if err != nil {
		t.Fatalf("reset.sh databases: %v", err)
	}
	want := demoDatabases(t)
	statement := regexp.MustCompile(`(?m)^(drop|create) database (?:if exists )?([a-z_][a-z0-9_]*)\b`)
	var dropped, created []string
	for _, m := range statement.FindAllStringSubmatch(calls, -1) {
		if m[1] == "drop" {
			dropped = append(dropped, m[2])
		} else {
			created = append(created, m[2])
		}
	}
	slices.Sort(dropped)
	slices.Sort(created)
	if !slices.Equal(dropped, want) {
		t.Errorf("dropped %q, want exactly the init script's %q", dropped, want)
	}
	if !slices.Equal(created, want) {
		t.Errorf("created %q, want %q", created, want)
	}
	if n := strings.Count(calls, "psql "); n != 1 {
		t.Errorf("psql ran %d times, want once (one session, stopping at the first error)", n)
	}
	if !strings.Contains(calls, "ON_ERROR_STOP=1") {
		t.Error("psql does not stop at the first error")
	}
	slots := regexp.MustCompile(`pg_drop_replication_slot\(slot_name\) from pg_replication_slots where database in \(([^)]*)\)`).FindStringSubmatch(calls)
	if slots == nil {
		t.Fatal("the replication slots are not dropped first")
	}
	if strings.Index(calls, "pg_drop_replication_slot") > strings.Index(calls, "drop database") {
		t.Error("a database is dropped before its replication slots")
	}
	var slotDBs []string
	for _, q := range strings.Split(slots[1], ",") {
		slotDBs = append(slotDBs, strings.Trim(q, "'"))
	}
	slices.Sort(slotDBs)
	if !slices.Equal(slotDBs, want) {
		t.Errorf("slots dropped in %q, want %q", slotDBs, want)
	}
	for _, kept := range []string{"postgres", "temporal", "temporal_visibility"} {
		if slices.Contains(dropped, kept) {
			t.Errorf("database %s is dropped", kept)
		}
	}
}

// hour is the hour field of a daily "M H * * *" schedule, or -1.
func hour(schedule string) int {
	f := strings.Fields(schedule)
	if len(f) != 5 || f[2] != "*" || f[3] != "*" || f[4] != "*" {
		return -1
	}
	h, err := strconv.Atoi(f[1])
	if err != nil {
		return -1
	}
	return h
}

// Both overlays run the reset before the load, never two of either at once, and every reset step is given the
// confirm value the demo-reset ConfigMap expects.
func TestHostedOverlay_RunsTheNightlyJobs(t *testing.T) {
	for name, text := range hostedRenders(t) {
		schedules := map[string]string{}
		var expect, reset string
		for _, d := range docs(text) {
			body := strings.Join(d.lines, "\n")
			if d.kind == "ConfigMap" && strings.HasPrefix(d.name, "demo-reset-") {
				if m := regexp.MustCompile(`(?m)^  DRIZZLE_DEMO_RESET_EXPECT: (\S+)$`).FindStringSubmatch(body); m != nil {
					expect = m[1]
				}
			}
			if d.kind != "CronJob" {
				continue
			}
			if d.name == "demo-reset" {
				reset = body
			}
			if d.name == "demo-load" && strings.Contains(body, "secretKeyRef") {
				t.Errorf("%s: demo-load mounts a Secret; inside the cluster it needs none", name)
			}
			if m := regexp.MustCompile(`(?m)^  schedule: "?([^"\n]+)"?$`).FindStringSubmatch(body); m != nil {
				schedules[d.name] = m[1]
			}
			if !strings.Contains(body, "concurrencyPolicy: Forbid") {
				t.Errorf("%s: CronJob %s may run twice at once", name, d.name)
			}
			if metaNamespace(d) != "drizzle" {
				t.Errorf("%s: CronJob %s is in namespace %q, want drizzle", name, d.name, metaNamespace(d))
			}
		}
		if expect == "" {
			t.Fatalf("%s: no demo-reset ConfigMap with DRIZZLE_DEMO_RESET_EXPECT", name)
		}
		steps := strings.Count(reset, "/jobs/reset.sh")
		confirmed := regexp.MustCompile(`name: DRIZZLE_DEMO_RESET_CONFIRM\s+value: `+regexp.QuoteMeta(expect)+`\n`).FindAllString(reset, -1)
		expected := regexp.MustCompile(`configMapRef:\s+name: demo-reset-`).FindAllString(reset, -1)
		if steps != 5 || len(confirmed) != steps || len(expected) != steps {
			t.Errorf("%s: %d reset.sh steps, %d given DRIZZLE_DEMO_RESET_CONFIRM=%s and %d the demo-reset ConfigMap; want 5 of each",
				name, steps, len(confirmed), expect, len(expected))
		}
		// Only stop, scale-down and start call the Kubernetes API, so only they get the token.
		if !strings.Contains(reset, "automountServiceAccountToken: false") ||
			strings.Count(reset, "mountPath: /var/run/secrets/kubernetes.io/serviceaccount") != 3 {
			t.Errorf("%s: demo-reset's token must be mounted in exactly the 3 steps that call the Kubernetes API", name)
		}
		resetAt, loadAt := schedules["demo-reset"], schedules["demo-load"]
		// The load runs on the data the reset seeds.
		if rh, lh := hour(resetAt), hour(loadAt); rh < 0 || lh < 0 || rh >= lh {
			t.Errorf("%s: demo-reset runs at %q and demo-load at %q, want both daily and the reset in an earlier hour", name, resetAt, loadAt)
		}
	}
}

const closeScheduleEnv = "DRIZZLE_POUR_CLOSE_SCHEDULE"

var cronJobSchedule = regexp.MustCompile(`(?m)^  schedule: "?([^"\n]+)"?$`)

// The VM overlay and the Compose fallback schedule pour's daily close once a day, after the nightly jobs: the reset,
// then the load, then the close, so the close settles the load's traffic instead of racing the reset. Compose, the local
// cluster and the hosted check on k3d (built on the local cluster) run no schedule: their tests close days themselves.
func TestHostedOverlay_SchedulesTheDailyCloseAfterTheNightlyJobs(t *testing.T) {
	vm := docs(render(t, hostedDir))
	entry := envEntry(t, vm, "pour", closeScheduleEnv)
	if len(entry) != 2 || !strings.HasPrefix(entry[1], "value: ") {
		t.Fatalf("pour's %s is %v, want a literal value", closeScheduleEnv, entry)
	}
	closeAt := strings.Trim(strings.TrimPrefix(entry[1], "value: "), `"'`)
	jobs := map[string]int{}
	for _, d := range vm {
		if m := cronJobSchedule.FindStringSubmatch(strings.Join(d.lines, "\n")); d.kind == "CronJob" && m != nil {
			jobs[d.name] = hour(m[1])
		}
	}
	reset, load, ok := jobs["demo-reset"], jobs["demo-load"], len(jobs) == 2
	if ch := hour(closeAt); !ok || ch <= load || ch <= reset {
		t.Errorf("the daily close runs at %q, want daily and in an hour after demo-reset (%d) and demo-load (%d)", closeAt, reset, load)
	}
	if !slices.Contains(composeService(t, composeFile, "pour"), closeScheduleEnv+`: "`+closeAt+`"`) {
		t.Errorf("the Compose fallback's pour does not set %s to the cluster's %q", closeScheduleEnv, closeAt)
	}
	for _, dir := range []string{filepath.Join(k8sDir, "overlays", "local"), filepath.Join(hostedDir, "k3d")} {
		if strings.Contains(render(t, dir), closeScheduleEnv) {
			t.Errorf("%s sets %s; only the hosted demo schedules the close", dir, closeScheduleEnv)
		}
	}
	composeFiles, err := filepath.Glob("../../deploy/compose/*.yml")
	if err != nil || len(composeFiles) == 0 {
		t.Fatalf("no Compose files: %v", err)
	}
	for _, f := range composeFiles {
		raw, err := os.ReadFile(f) //nolint:gosec // the repository's own Compose files
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), closeScheduleEnv) {
			t.Errorf("%s sets %s; Compose closes days itself", f, closeScheduleEnv)
		}
	}
}

// load.sh against a stand-in network-sim: one POST /v1/load with the seed's card, the key and the basic auth, and
// neither the card nor the password in curl's argv.
func TestLoadScript_PostsTheSeedCard(t *testing.T) {
	for _, tool := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	type request struct {
		method, path, key, user, pass string
		body                          map[string]any
	}
	var got []request
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		req := request{method: r.Method, path: r.URL.Path, key: r.Header.Get("Idempotency-Key"), user: user, pass: pass}
		if err := json.NewDecoder(r.Body).Decode(&req.body); err != nil {
			t.Errorf("load body: %v", err)
		}
		got = append(got, req)
		_, _ = io.WriteString(w, `{"sent":3,"approved":3}`)
	}))
	defer sim.Close()

	dir := filepath.ToSlash(t.TempDir())
	state := dir + "/ada.env"
	if err := os.WriteFile(state, []byte("PASSWORD=ab12\nCARD_NUMBER=9999420000000001\nCARD_EXPIRY=1229\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "../../deploy/hosted/jobs/load.sh")
	cmd.Env = append(os.Environ(), "DRIZZLE_DEMO_STATE="+state, "DRIZZLE_NETWORK_SIM_URL="+sim.URL, `DRIZZLE_LOAD_AUTH=ops:p"w\x`,
		"DRIZZLE_LOAD_RATE=3", "DRIZZLE_LOAD_SECONDS=1", "DRIZZLE_LOAD_KEY=demo-load-123")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("load.sh: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"approved":3`) {
		t.Errorf("load.sh printed %q, want the run's summary", out)
	}
	want := request{method: http.MethodPost, path: "/v1/load", key: "demo-load-123", user: "ops", pass: `p"w\x`, body: map[string]any{
		"cards":           []any{map[string]any{"pan": "9999420000000001", "expiry": "1229"}},
		"rate_per_second": 3.0, "duration_seconds": 1.0, "amount_minor": 1.0,
	}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("network-sim got %+v, want one %+v", got, want)
	}
}

func TestLoadScript_RefusesWithoutTheSeedCard(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	dir := filepath.ToSlash(t.TempDir())
	for name, content := range map[string]string{"no file": "", "no card": "PASSWORD=ab12\nCARD_NUMBER=\nCARD_EXPIRY=\n"} {
		state := dir + "/" + strings.ReplaceAll(name, " ", "-")
		if content != "" {
			if err := os.WriteFile(state, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("sh", "../../deploy/hosted/jobs/load.sh")
		cmd.Env = append(os.Environ(), "DRIZZLE_DEMO_STATE="+state, "DRIZZLE_NETWORK_SIM_URL=http://127.0.0.1:1")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "load: ") {
			t.Errorf("%s: load.sh did not refuse: %v %s", name, err, out)
		}
	}
}
