//go:build k3d || compose

package k8s_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// The hosted edge from outside the cluster (tag k3d), or from outside the Compose fallback (tag compose, through Caddy:
// make hosted-compose-check), after `make hosted-secrets` and `make hosted-check`: each public route
// answers without credentials, each control route refuses them, and nothing reaches an ops gRPC. Requests go to the
// k3d load balancer's host ports with the route's host name. The basic-auth password is read from .secrets and never
// logged; failures print status codes only.

const hostedContext = "k3d-drizzle-hosted"

const (
	networkHost  = "network.drizzle.localhost"
	temporalHost = "temporal.drizzle.localhost"
	grafanaHost  = "grafana.drizzle.localhost"
)

var publicHosts = []string{"drizzle.localhost", "accounts.drizzle.localhost", networkHost, grafanaHost, temporalHost}

type edge struct {
	https, http string
	user, pass  string
}

func newEdge(t *testing.T) edge {
	t.Helper()
	raw, err := os.ReadFile(hostedDir + "/.secrets/app.env")
	if err != nil {
		t.Skip("deploy/hosted/.secrets/app.env is missing: run make hosted-secrets and make hosted-check first")
	}
	e := edge{https: envOr("DRIZZLE_HOSTED_HTTPS", "127.0.0.1:18443"), http: envOr("DRIZZLE_HOSTED_HTTP", "127.0.0.1:18080")}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "DRIZZLE_DASHBOARD_OPS_AUTH="); ok {
			e.user, e.pass, _ = strings.Cut(v, ":")
		}
	}
	if e.pass == "" {
		t.Fatal("app.env has no DRIZZLE_DASHBOARD_OPS_AUTH")
	}
	return e
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

type call struct {
	scheme, method, host, path string
	header                     http.Header
	body                       []byte
	user, pass                 string
}

// reply is what a test reads of a response, whose body is already read and closed.
type reply struct {
	status          int
	header, trailer http.Header
	proto           string
	body            []byte
}

// do sends c to the load balancer with c.host as the Host and TLS server name, keeping the raw path, and follows no
// redirect.
func (e edge) do(t *testing.T, c call) reply {
	t.Helper()
	resp, err := e.try(t, c)
	if err != nil {
		t.Fatalf("%s %s %s: %v", c.method, c.host, c.path, err)
	}
	return resp
}

// try is do, but a transport error comes back, for a host that has no certificate and so no route.
func (e edge) try(t *testing.T, c call) (reply, error) {
	t.Helper()
	addr := e.https
	if c.scheme == "http" {
		addr = e.http
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, c.method, c.scheme+"://"+addr+c.path, bytes.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = c.host
	for k, vs := range c.header {
		req.Header[k] = vs
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{ServerName: c.host, InsecureSkipVerify: true}, //nolint:gosec // Traefik's default certificate on k3d
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s %s: reading the body: %v", c.method, c.host, c.path, err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, trailer: resp.Trailer, proto: resp.Proto, body: body}, nil
}

func basicChallenge(resp reply) bool {
	return strings.HasPrefix(resp.header.Get("WWW-Authenticate"), "Basic")
}

func TestK3d_AllPodsReady(t *testing.T) {
	newEdge(t)
	out, err := exec.Command("kubectl", "--context", hostedContext, "-n", "drizzle", "get", "pods", "-o", "json").Output()
	if err != nil {
		t.Fatalf("kubectl get pods: %v", err)
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Phase      string `json:"phase"`
				Conditions []struct {
					Type, Status string
				} `json:"conditions"`
				ContainerStatuses []struct {
					State struct {
						Waiting *struct {
							Reason string `json:"reason"`
						} `json:"waiting"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &pods); err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) == 0 {
		t.Fatal("no pods in namespace drizzle")
	}
	// A Job may have retried, so a Job passes when one of its pods succeeded.
	jobDone := map[string]bool{}
	for _, p := range pods.Items {
		for _, c := range p.Status.ContainerStatuses {
			if w := c.State.Waiting; w != nil && (w.Reason == "CrashLoopBackOff" || w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull" || w.Reason == "CreateContainerConfigError") {
				t.Errorf("pod %s: %s", p.Metadata.Name, w.Reason)
			}
		}
		if job := p.Metadata.Labels["batch.kubernetes.io/job-name"]; job != "" {
			jobDone[job] = jobDone[job] || p.Status.Phase == "Succeeded"
			continue
		}
		ready := false
		for _, c := range p.Status.Conditions {
			ready = ready || (c.Type == "Ready" && c.Status == "True")
		}
		if !ready {
			t.Errorf("pod %s is not Ready (phase %s)", p.Metadata.Name, p.Status.Phase)
		}
	}
	for job, done := range jobDone {
		if !done {
			t.Errorf("Job %s has no succeeded pod", job)
		}
	}
}

// Every Drizzle row of the public-surface table in docs/hosting.md, from outside the cluster: a public row answers
// without credentials, a basic-auth row asks for them.
func TestK3d_PublicSurfaceAnswersAsListed(t *testing.T) {
	e := newEdge(t)
	rows, _ := publicSurface(t)
	for _, row := range rows {
		f := strings.Fields(row) // host, path prefix, service:port, then the auth (two words for basic auth)
		host, path, auth := f[0], f[1], strings.Join(f[3:], " ")
		resp := e.do(t, call{scheme: "https", method: "GET", host: host, path: path})
		switch auth {
		case "public":
			if basicChallenge(resp) || resp.status >= 500 {
				t.Errorf("GET %s%s without credentials: %d, want the service's own answer", host, path, resp.status)
			}
		case "basic auth":
			if resp.status != http.StatusUnauthorized || !basicChallenge(resp) {
				t.Errorf("GET %s%s without credentials: %d, want 401 with a Basic challenge", host, path, resp.status)
			}
		default:
			t.Errorf("public-surface row %q: unknown auth %q", row, auth)
		}
	}
}

// Every control route of network-sim, and its catch-all.
var controlCalls = []struct{ method, path string }{
	{"POST", "/v1/authorizations"}, {"POST", "/v1/reversals"}, {"POST", "/v1/load"}, {"POST", "/v1/captures"},
	{"POST", "/v1/refunds"}, {"POST", "/v1/force-posts"}, {"POST", "/v1/days/close"}, {"POST", "/v1/scenarios/happy-path"},
	{"GET", "/v1/faults"}, {"PUT", "/v1/faults"}, {"GET", "/v1/interchange"}, {"PUT", "/v1/interchange"},
	{"GET", "/v1/clearing-files/2026-01-01"}, {"GET", "/v1/settlement-advice/2026-01-01"},
	{"GET", "/v1/settlements/2026-01-01"}, {"GET", "/"}, {"GET", "/v1/acquirer"},
}

func TestK3d_ControlPathsNeedBasicAuth(t *testing.T) {
	e := newEdge(t)
	for _, c := range controlCalls {
		if resp := e.do(t, call{scheme: "https", method: c.method, host: networkHost, path: c.path}); resp.status != http.StatusUnauthorized || !basicChallenge(resp) {
			t.Errorf("%s %s without credentials: %d, want 401 with a Basic challenge", c.method, c.path, resp.status)
		}
		if resp := e.do(t, call{scheme: "https", method: c.method, host: networkHost, path: c.path, user: e.user, pass: e.pass + "x"}); resp.status != http.StatusUnauthorized {
			t.Errorf("%s %s with a wrong password: %d, want 401", c.method, c.path, resp.status)
		}
		if resp := e.do(t, call{scheme: "http", method: c.method, host: networkHost, path: c.path}); resp.status < 300 || (resp.status >= 400 && resp.status != http.StatusNotFound) {
			t.Errorf("%s %s over HTTP: %d, want a redirect or 404", c.method, c.path, resp.status)
		}
	}
	if resp := e.do(t, call{scheme: "https", method: "GET", host: networkHost, path: "/v1/faults", user: e.user, pass: e.pass}); resp.status != http.StatusOK {
		t.Errorf("GET /v1/faults with the credentials: %d, want 200", resp.status)
	}
	for _, path := range []string{"/v1/acquirer/../faults", "/v1/acquirer/%2e%2e/faults", "/v1/acquirer/%2E%2E/faults"} {
		if resp := e.do(t, call{scheme: "https", method: "GET", host: networkHost, path: path}); resp.status == http.StatusOK {
			t.Errorf("GET %s without credentials: 200, a control path answered through the acquirer prefix", path)
		}
	}
}

func TestK3d_AcquirerPathStaysPublic(t *testing.T) {
	e := newEdge(t)
	preflight := http.Header{"Origin": {"https://shop.localhost"}, "Access-Control-Request-Method": {"POST"}}
	if resp := e.do(t, call{scheme: "https", method: "OPTIONS", host: networkHost, path: "/v1/acquirer/payment_tokens", header: preflight}); resp.status == http.StatusUnauthorized || basicChallenge(resp) {
		t.Errorf("OPTIONS /v1/acquirer/payment_tokens: %d, want network-sim's answer, not Traefik's basic auth", resp.status)
	}
	resp := e.do(t, call{
		scheme: "https", method: "POST", host: networkHost, path: "/v1/acquirer/authorizations",
		header: http.Header{"Content-Type": {"application/json"}}, body: []byte("{}"),
	})
	// network-sim's own refusal of a missing merchant key is JSON and never a Basic challenge, which only the
	// middleware sends.
	if basicChallenge(resp) || !strings.Contains(resp.header.Get("Content-Type"), "json") ||
		(resp.status != http.StatusBadRequest && resp.status != http.StatusUnauthorized && resp.status != http.StatusForbidden) {
		t.Errorf("POST /v1/acquirer/authorizations without a key: %d (%s), want network-sim's JSON 400, 401 or 403", resp.status, resp.header.Get("Content-Type"))
	}
}

func TestK3d_OpsGrpcHasNoRoute(t *testing.T) {
	e := newEdge(t)
	// An empty grpc.health.v1.HealthCheckRequest in gRPC's length-prefixed framing.
	frame := []byte{0, 0, 0, 0, 0}
	hosts := append([]string{"pour.drizzle.localhost", "recon.drizzle.localhost"}, publicHosts...)
	for _, host := range hosts {
		resp, err := e.try(t, call{
			scheme: "https", method: "POST", host: host, path: "/grpc.health.v1.Health/Check", body: frame,
			header: http.Header{"Content-Type": {"application/grpc"}, "Te": {"trailers"}},
		})
		if err != nil {
			if slices.Contains(publicHosts, host) {
				t.Fatalf("POST %s: %v", host, err)
			}
			continue // Caddy has no certificate for a host it does not serve: no route
		}
		if resp.header.Get("Grpc-Status") == "0" || resp.trailer.Get("Grpc-Status") == "0" {
			t.Errorf("%s answered a gRPC health check (HTTP %d, %s)", host, resp.status, resp.proto)
		}
	}
}

func TestK3d_TemporalUIRequiresBasicAuth(t *testing.T) {
	e := newEdge(t)
	if resp := e.do(t, call{scheme: "https", method: "GET", host: temporalHost, path: "/"}); resp.status != http.StatusUnauthorized || !basicChallenge(resp) {
		t.Errorf("GET / without credentials: %d, want 401 with a Basic challenge", resp.status)
	}
	resp := e.do(t, call{scheme: "https", method: "GET", host: temporalHost, path: "/", user: e.user, pass: e.pass})
	if resp.status == http.StatusUnauthorized || resp.status >= 500 || resp.header.Get("WWW-Authenticate") != "" {
		t.Errorf("GET / with the credentials: %d, want the Temporal UI", resp.status)
	}
}

func TestK3d_GrafanaAnonymousReadOnly(t *testing.T) {
	e := newEdge(t)
	get := func(path, user, pass string) (int, []byte) {
		resp := e.do(t, call{scheme: "https", method: "GET", host: grafanaHost, path: path, user: user, pass: pass})
		return resp.status, resp.body
	}
	status, body := get("/api/search?type=dash-db", "", "")
	var found []struct {
		UID string `json:"uid"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &found) != nil || len(found) == 0 {
		t.Fatalf("GET /api/search anonymously: %d with %d dashboards, want 200 with the provisioned dashboards", status, len(found))
	}
	if status, _ := get("/api/dashboards/uid/"+found[0].UID, "", ""); status != http.StatusOK {
		t.Errorf("GET /api/dashboards/uid/%s anonymously: %d, want 200", found[0].UID, status)
	}
	resp := e.do(t, call{
		scheme: "https", method: "POST", host: grafanaHost, path: "/api/dashboards/db",
		header: http.Header{"Content-Type": {"application/json"}}, body: []byte(`{"dashboard":{"title":"anonymous write"}}`),
	})
	if resp.status != http.StatusUnauthorized && resp.status != http.StatusForbidden {
		t.Errorf("POST /api/dashboards/db anonymously: %d, want 401 or 403", resp.status)
	}
	if status, _ := get("/api/admin/settings", "", ""); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Errorf("GET /api/admin/settings anonymously: %d, want 401 or 403", status)
	}
	if status, _ := get("/api/admin/settings", "admin", "any-password"); status == http.StatusOK {
		t.Error("GET /api/admin/settings with basic auth: 200, but basic auth must be off")
	}
}
