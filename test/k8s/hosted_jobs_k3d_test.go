//go:build k3d

package k8s_test

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The nightly jobs on the k3d cluster that `make hosted-check` builds. Each run is a Job made from its CronJob, as the
// schedule would make it. A reset takes several minutes: it stops the connectors, scales the services down and up, and
// seeds Ada's story.

// kubectl runs kubectl against the hosted k3d cluster's drizzle namespace and returns its trimmed output.
func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("kubectl", append([]string{"--context", hostedContext, "-n", "drizzle"}, args...)...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// runCronJob makes a Job from the CronJob and waits until it completes, failing the test with its logs' tail if it
// fails or runs past the timeout.
func runCronJob(t *testing.T, cronJob string, timeout time.Duration) {
	t.Helper()
	job := cronJob + "-test-" + strconv.FormatInt(time.Now().Unix(), 10)
	kubectl(t, "create", "job", job, "--from=cronjob/"+cronJob)
	deadline := time.Now().Add(timeout)
	for {
		state := kubectl(t, "get", "job", job, "-o",
			`jsonpath={.status.conditions[?(@.type=="Complete")].status},{.status.conditions[?(@.type=="Failed")].status}`)
		if state == "True," {
			return
		}
		if strings.HasSuffix(state, "True") || time.Now().After(deadline) {
			logs, _ := exec.Command("kubectl", "--context", hostedContext, "-n", "drizzle", "logs", "job/"+job, "--all-containers", "--tail=40").CombinedOutput() //nolint:gosec // fixed arguments
			t.Fatalf("Job %s did not complete (conditions %q):\n%s", job, state, logs)
		}
		time.Sleep(5 * time.Second)
	}
}

// dbCount runs a count query in a demo database through the Postgres pod.
func dbCount(t *testing.T, db, query string) int {
	t.Helper()
	out := kubectl(t, "exec", "deploy/postgres", "--", "psql", "-U", "drizzle", "-d", db, "-tAc", query)
	n, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("%s: %q is not a count", query, out)
	}
	return n
}

type seedCounts struct{ customers, accounts, cards int }

func accountsCounts(t *testing.T) seedCounts {
	t.Helper()
	return seedCounts{
		customers: dbCount(t, "accounts", "select count(*) from customers"),
		accounts:  dbCount(t, "accounts", "select count(*) from accounts"),
		cards:     dbCount(t, "accounts", "select count(*) from cards"),
	}
}

func TestK3d_ResetTwiceReturnsToSeed(t *testing.T) {
	e := newEdge(t)
	runCronJob(t, "demo-reset", 20*time.Minute)
	seed := accountsCounts(t)
	if seed.customers == 0 || seed.cards == 0 {
		t.Fatalf("after the reset: %+v, want the seed's customer and card", seed)
	}

	// A visitor between the resets: a sign-up through the public route and a tap through the control path.
	raw := make([]byte, 12)
	_, _ = rand.Read(raw)
	email := "visitor-" + hex.EncodeToString(raw[:4]) + "@example.test"
	signup := e.do(t, call{scheme: "https", method: http.MethodPost, host: "accounts.drizzle.localhost", path: "/v1/customers",
		header: http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"visitor-" + hex.EncodeToString(raw)}},
		body:   []byte(`{"email":"` + email + `","password":"` + hex.EncodeToString(raw) + `"}`)})
	if signup.status != http.StatusCreated {
		t.Fatalf("visitor sign-up: status %d", signup.status)
	}
	taps := dbCount(t, "network_sim", "select count(*) from authorizations")
	tap := e.do(t, call{scheme: "https", method: http.MethodPost, host: networkHost, path: "/v1/authorizations",
		header: http.Header{"Content-Type": {"application/json"}}, user: e.user, pass: e.pass,
		body: []byte(`{"pan":"9999420000000000","expiry":"3012","amount_minor":100,"merchant_id":"SIMCOFFEE000001"}`)})
	if tap.status != http.StatusOK {
		t.Fatalf("visitor tap: status %d", tap.status)
	}
	if got := accountsCounts(t); got.customers != seed.customers+1 {
		t.Fatalf("after the visitor: %+v, want one customer more than the seed's %+v", got, seed)
	}
	if got := dbCount(t, "network_sim", "select count(*) from authorizations"); got <= taps {
		t.Fatalf("the visitor's tap wrote no authorization (%d before, %d after)", taps, got)
	}

	runCronJob(t, "demo-reset", 20*time.Minute)
	if got := accountsCounts(t); got != seed {
		t.Errorf("after the second reset: %+v, want the seed's %+v", got, seed)
	}
	if n := dbCount(t, "accounts", "select count(*) from customers where email = '"+email+"'"); n != 0 {
		t.Errorf("the visitor is still there after the reset")
	}
	if n := dbCount(t, "network_sim", "select count(*) from authorizations where pan = '9999420000000000'"); n != 0 {
		t.Errorf("the visitor's tap is still there after the reset")
	}
}

func TestK3d_NightlyLoadWritesTaps(t *testing.T) {
	newEdge(t)
	if dbCount(t, "accounts", "select count(*) from cards") == 0 {
		runCronJob(t, "demo-reset", 20*time.Minute) // the load taps the card the reset seeds
	}
	// The load's taps are the only 1-cent ones: the seed's are dollars.
	const loadApproved = "select count(*) from authorizations where amount_minor = 1 and response_code = '00'"
	before := dbCount(t, "network_sim", "select count(*) from authorizations")
	approvedBefore := dbCount(t, "network_sim", loadApproved)
	runCronJob(t, "demo-load", 10*time.Minute)
	after := dbCount(t, "network_sim", "select count(*) from authorizations")
	// The CronJob runs 5 taps a second for 60 seconds; a generator that falls behind may send a few fewer.
	if after-before < 250 {
		t.Errorf("the load wrote %d authorizations, want about 300", after-before)
	}
	if dbCount(t, "network_sim", loadApproved) == approvedBefore {
		t.Error("no load tap was approved: the load did not use the seed's card")
	}
}
