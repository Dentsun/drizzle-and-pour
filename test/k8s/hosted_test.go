package k8s_test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The hosted overlay (deploy/hosted) checked without a cluster: its routes are exactly the public-surface table in
// docs/hosting.md, nothing routes to an internal service, the services run hardened, and every Secret it reads is one
// `make hosted-secrets` writes. The cluster check is `make hosted-check` and the k3d-tagged tests beside this file.

const (
	hostedDir    = "../../deploy/hosted"
	hostingDoc   = "../../docs/hosting.md"
	exampleEnv   = "../../deploy/hosted/secrets.example.env"
	controlAuth  = "control-auth"
	edgeAuth     = "drizzle-edge-auth"
	vmResolver   = "le"
	stageResolve = "le-staging"
)

// hostedRenders are the VM overlay and the k3d one, by name.
func hostedRenders(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{"vm": render(t, hostedDir), "k3d": render(t, filepath.Join(hostedDir, "k3d"))}
}

// route is one rendered IngressRoute. Each IngressRoute holds exactly one route, so the router's priority and
// middlewares read off a single document.
type route struct {
	name, namespace, host, path, service, port, auth, resolver string
	priority                                                   int
}

var matchRule = regexp.MustCompile("^Host\\(`([^`]+)`\\)(?: && PathPrefix\\(`([^`]+)`\\))?$")

func (r route) row() string {
	return strings.Join([]string{r.host, r.path, r.service + ":" + r.port, r.auth}, " ")
}

func metaNamespace(d doc) string {
	inMeta := false
	for _, l := range d.lines {
		switch {
		case l == "metadata:":
			inMeta = true
		case inMeta && !strings.HasPrefix(l, " "):
			return ""
		case inMeta && strings.HasPrefix(l, "  namespace: "):
			return strings.TrimSpace(strings.TrimPrefix(l, "  namespace: "))
		}
	}
	return ""
}

func ingressRoutes(t *testing.T, text string) []route {
	t.Helper()
	var out []route
	for _, d := range docs(text) {
		if d.kind != "IngressRoute" {
			continue
		}
		r := route{name: d.name, namespace: metaNamespace(d), priority: -1}
		var section string
		var middlewares []string
		matches := 0
		for _, l := range d.lines {
			v := strings.TrimPrefix(strings.TrimSpace(l), "- ")
			key, val, _ := strings.Cut(v, ":")
			val = strings.Trim(strings.TrimSpace(val), `"'`)
			switch {
			case key == "match":
				matches++
				m := matchRule.FindStringSubmatch(val)
				if m == nil {
					t.Fatalf("IngressRoute %s: rule %q is not Host(...) or Host(...) && PathPrefix(...)", d.name, val)
				}
				r.host, r.path = m[1], m[2]
				if r.path == "" {
					r.path = "/"
				}
			case key == "priority":
				r.priority, _ = strconv.Atoi(val)
			case key == "middlewares" || key == "services" || key == "tls" || key == "entryPoints":
				section = key
			case key == "certResolver":
				r.resolver = val
			case key == "name" && section == "middlewares":
				middlewares = append(middlewares, val)
			case key == "name" && section == "services":
				r.service = val
			case key == "port" && section == "services":
				r.port = val
			}
		}
		if matches != 1 {
			t.Fatalf("IngressRoute %s holds %d routes, want exactly 1", d.name, matches)
		}
		switch {
		case len(middlewares) == 0:
			r.auth = "public"
		case slices.Equal(middlewares, []string{controlAuth}):
			r.auth = "basic auth"
		default:
			r.auth = "middlewares " + strings.Join(middlewares, ",")
		}
		out = append(out, r)
	}
	return out
}

// publicSurface reads the table between the public-surface markers in docs/hosting.md: one row per routed host and
// path prefix, with the owning repository.
func publicSurface(t *testing.T) (drizzle []string, all [][]string) {
	t.Helper()
	raw, err := os.ReadFile(hostingDoc)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "<!-- public-surface:begin -->")
	table, _, ok2 := strings.Cut(rest, "<!-- public-surface:end -->")
	if !ok || !ok2 {
		t.Fatal("docs/hosting.md has no public-surface markers")
	}
	for _, l := range strings.Split(strings.ReplaceAll(table, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "|") || strings.HasPrefix(l, "| Host") || strings.HasPrefix(l, "| ---") {
			continue
		}
		var cells []string
		for _, c := range strings.Split(strings.Trim(l, "|"), "|") {
			cells = append(cells, strings.Trim(strings.TrimSpace(c), "`"))
		}
		if len(cells) != 5 {
			t.Fatalf("public-surface row %q has %d cells, want Host, Path prefix, Service:port, Auth, Owner", l, len(cells))
		}
		all = append(all, cells)
		if cells[4] == "Drizzle" {
			drizzle = append(drizzle, strings.Join(cells[:4], " "))
		}
	}
	if len(drizzle) == 0 {
		t.Fatal("the public-surface table has no Drizzle rows")
	}
	return drizzle, all
}

func TestHostedOverlay_RendersWithoutPlaintextSecrets(t *testing.T) {
	for name, text := range hostedRenders(t) {
		if leaks := secretValues(name, text); len(leaks) > 0 {
			t.Errorf("secret values in the %s render:\n%s", name, strings.Join(leaks, "\n"))
		}
		for _, d := range docs(text) {
			if d.kind == "Secret" {
				t.Errorf("%s render holds Secret %s: Secrets come from make hosted-secrets", name, d.name)
			}
		}
		if strings.Contains(text, "-----BEGIN ") {
			t.Errorf("%s render holds a PEM block", name)
		}
	}
	vm := docs(render(t, hostedDir))
	for _, c := range []struct{ deployment, env string }{
		{"treasury", "DRIZZLE_CHAIN_RPC_URL"},
		{"network-sim", "DRIZZLE_NETWORK_SIM_RPC_URL"},
	} {
		// secretEnvName does not flag _URL, and the RPC URL may carry a provider key.
		if e := envEntry(t, vm, c.deployment, c.env); !slices.Contains(e, "secretKeyRef:") {
			t.Errorf("%s %s is not a secretKeyRef: %q", c.deployment, c.env, e)
		}
	}
}

func TestHostedOverlay_RoutesAreThePublicSurface(t *testing.T) {
	want, _ := publicSurface(t)
	slices.Sort(want)
	for name, text := range hostedRenders(t) {
		routes := ingressRoutes(t, text)
		var got []string
		for _, r := range routes {
			got = append(got, r.row())
			if r.auth == "basic auth" && (r.service != "network-sim" || r.path != "/") && r.service != "temporal-ui" {
				t.Errorf("%s: route %s is behind basic auth, but only network-sim's catch-all and Temporal UI should be", name, r.name)
			}
			if r.priority <= 0 {
				t.Errorf("%s: route %s has no explicit priority", name, r.name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: rendered routes differ from the public-surface table in docs/hosting.md\n got: %q\nwant: %q", name, got, want)
		}
		// A longer prefix on the same host must win, or the catch-all swallows the acquirer API (or the reverse).
		for _, a := range routes {
			for _, b := range routes {
				if a.host == b.host && len(a.path) > len(b.path) && a.priority <= b.priority {
					t.Errorf("%s: route %s (%s) does not outrank route %s (%s)", name, a.name, a.path, b.name, b.path)
				}
			}
		}
	}
}

func TestHostedOverlay_OpsGrpcHasNoRoute(t *testing.T) {
	internal := []string{
		"pour", "recon", "ledger", "policy", "card-auth", "signer", "treasury", "bank-sim", "postgres", "kafka", "connect",
		"temporal", "prometheus", "tempo", "otel-collector",
	}
	for name, text := range hostedRenders(t) {
		for _, d := range docs(text) {
			switch d.kind {
			case "IngressRoute", "Ingress":
			case "IngressRouteTCP", "IngressRouteUDP":
				t.Errorf("%s: %s %s routes raw TCP or UDP", name, d.kind, d.name)
				continue
			default:
				continue
			}
			inMeta := false
			for _, l := range d.lines {
				if l == "metadata:" {
					inMeta = true
					continue
				}
				if inMeta && !strings.HasPrefix(l, " ") {
					inMeta = false
				}
				if v, ok := strings.CutPrefix(strings.TrimPrefix(strings.TrimSpace(l), "- "), "name: "); ok && !inMeta && slices.Contains(internal, v) {
					t.Errorf("%s: %s %s routes to internal service %s", name, d.kind, d.name, v)
				}
			}
		}
	}
}

// envEntry is the env entry `name` of the Deployment's container: its lines, trimmed, from `- name:` up to the next
// entry.
func envEntry(t *testing.T, rendered []doc, deployment, name string) []string {
	t.Helper()
	for _, d := range rendered {
		if d.kind != "Deployment" || d.name != deployment {
			continue
		}
		for i, l := range d.lines {
			if strings.TrimSpace(l) != "- name: "+name {
				continue
			}
			indent := len(l) - len(strings.TrimLeft(l, " "))
			out := []string{strings.TrimSpace(l)}
			for _, n := range d.lines[i+1:] {
				if len(n)-len(strings.TrimLeft(n, " ")) <= indent {
					break
				}
				out = append(out, strings.TrimSpace(n))
			}
			return out
		}
		t.Errorf("Deployment %s has no env %s", deployment, name)
		return nil
	}
	t.Fatalf("no Deployment %s", deployment)
	return nil
}

func TestHostedOverlay_HardensTheServices(t *testing.T) {
	for name, text := range hostedRenders(t) {
		rendered := docs(text)
		fromSecret := func(deployment, env, secret string) []string {
			e := envEntry(t, rendered, deployment, env)
			if !slices.Contains(e, "secretKeyRef:") || !slices.Contains(e, "name: "+secret) || !slices.Contains(e, "key: "+env) {
				t.Errorf("%s: %s %s is not key %s of Secret %s: %q", name, deployment, env, env, secret, e)
			}
			if slices.Contains(e, "optional: true") {
				t.Errorf("%s: %s %s is optional", name, deployment, env)
			}
			return e
		}
		literal := func(deployment, env, want string) {
			if e := envEntry(t, rendered, deployment, env); !slices.Contains(e, "value: "+want) && !slices.Contains(e, `value: "`+want+`"`) {
				t.Errorf("%s: %s %s = %q, want %s", name, deployment, env, e, want)
			}
		}
		for _, svc := range []string{"pour", "recon", "dashboard"} {
			fromSecret(svc, "DRIZZLE_OPS_USER", "drizzle-app")
			fromSecret(svc, "DRIZZLE_OPS_PASSWORD", "drizzle-app")
		}
		literal("pour", "DRIZZLE_OPS_AUTH_REQUIRED", "1")
		literal("recon", "DRIZZLE_OPS_AUTH_REQUIRED", "1")
		fromSecret("dashboard", "DRIZZLE_DASHBOARD_OPS_AUTH", "drizzle-app")
		literal("dashboard", "DRIZZLE_DASHBOARD_NETWORK_SIM_URL", "http://network-sim:8091")
		literal("accounts-api", "DRIZZLE_TRUST_FORWARDED_FOR", "1")
		literal("accounts-api", "DRIZZLE_TRUSTED_PROXIES", "10.42.0.0/16")
		fromSecret("network-sim", "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS", "drizzle-app")
		literal("network-sim", "DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS", "SHOP30000000001=https://shop.localhost")

		helm := 0
		for _, d := range rendered {
			switch d.kind {
			case "HelmChartConfig":
				helm++
				if d.name != "traefik" || metaNamespace(d) != "kube-system" {
					t.Errorf("%s: HelmChartConfig %s/%s, want kube-system/traefik (k3s ignores any other)", name, metaNamespace(d), d.name)
				}
				var policy bool
				for _, l := range d.lines {
					policy = policy || strings.TrimSpace(l) == "externalTrafficPolicy: Local"
				}
				if !policy {
					t.Errorf("%s: Traefik's Service does not keep the client address (externalTrafficPolicy: Local)", name)
				}
			case "IngressRoute", "Middleware":
				if ns := metaNamespace(d); ns != "drizzle" {
					t.Errorf("%s: %s %s is in namespace %q, want drizzle", name, d.kind, d.name, ns)
				}
			}
		}
		if helm != 1 {
			t.Errorf("%s: %d HelmChartConfigs, want 1", name, helm)
		}

		wantResolver := vmResolver
		if name == "k3d" {
			wantResolver = "" // k3d never calls Let's Encrypt: Traefik serves its default certificate.
		}
		for _, r := range ingressRoutes(t, text) {
			if r.resolver != wantResolver {
				t.Errorf("%s: route %s uses certResolver %q, want %q", name, r.name, r.resolver, wantResolver)
			}
		}
	}
}

func TestHostedOverlay_StagingSwitchesResolver(t *testing.T) {
	routes := ingressRoutes(t, render(t, "testdata/staging"))
	if len(routes) == 0 {
		t.Fatal("the staging render has no IngressRoute")
	}
	for _, r := range routes {
		if r.resolver != stageResolve {
			t.Errorf("route %s uses certResolver %q, want %q", r.name, r.resolver, stageResolve)
		}
	}
}

// exampleKeys reads secrets.example.env: each `# Secret <name>` comment opens a group, and each KEY= line under it is a
// key of that Secret. Every value must be empty.
func exampleKeys(t *testing.T) map[string][]string {
	t.Helper()
	f, err := os.Open(exampleEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	groups := map[string][]string{}
	current := ""
	s := bufio.NewScanner(f)
	for s.Scan() {
		l := strings.TrimSpace(s.Text())
		if rest, ok := strings.CutPrefix(l, "# Secret "); ok {
			current = strings.TrimRight(strings.Fields(rest)[0], ",:")
			groups[current] = []string{}
			continue
		}
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok || current == "" {
			t.Fatalf("secrets.example.env: %q is not KEY= under a # Secret <name> line", l)
		}
		if v != "" {
			t.Errorf("secrets.example.env: %s has a value; the example holds names only", k)
		}
		groups[current] = append(groups[current], k)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return groups
}

// secretRefs lists every Secret key a render reads, as "secret/key", and every Secret it reads whole (a volume, an
// envFrom), as "secret/".
func secretRefs(text string) []string {
	var refs []string
	for _, d := range docs(text) {
		for i, l := range d.lines {
			t := strings.TrimPrefix(strings.TrimSpace(l), "- ")
			switch {
			case t == "secretKeyRef:" || t == "secretRef:":
				indent := len(l) - len(strings.TrimLeft(l, " -"))
				var name, key string
				for _, n := range d.lines[i+1:] {
					if len(n)-len(strings.TrimLeft(n, " ")) <= indent {
						break
					}
					k, v, _ := strings.Cut(strings.TrimSpace(n), ": ")
					switch k {
					case "name":
						name = v
					case "key":
						key = v
					}
				}
				refs = append(refs, name+"/"+key)
			case strings.HasPrefix(t, "secretName: "):
				refs = append(refs, strings.TrimPrefix(t, "secretName: ")+"/")
			case d.kind == "Middleware" && strings.HasPrefix(t, "secret: "):
				// Traefik reads a basic-auth Secret's single key as htpasswd lines.
				refs = append(refs, strings.TrimPrefix(t, "secret: ")+"/users")
			}
		}
	}
	return refs
}

func TestHostedOverlay_SecretKeysAreGenerated(t *testing.T) {
	groups := exampleKeys(t)
	for name, text := range hostedRenders(t) {
		refs := secretRefs(text)
		if !slices.Contains(refs, edgeAuth+"/users") {
			t.Errorf("%s: no Middleware reads Secret %s", name, edgeAuth)
		}
		if name == "vm" && !slices.Contains(refs, "drizzle-chain/DRIZZLE_CHAIN_RPC_URL") {
			t.Errorf("vm: no workload reads the chain from Secret drizzle-chain")
		}
		for _, ref := range refs {
			secret, key, _ := strings.Cut(ref, "/")
			keys, ok := groups[secret]
			switch {
			case !ok:
				t.Errorf("%s reads Secret %s, which secrets.example.env does not list", name, secret)
			case key != "" && !slices.Contains(keys, key):
				t.Errorf("%s reads key %s of Secret %s, which secrets.example.env does not list there", name, key, secret)
			}
		}
	}
}

// The make target is the only writer of the hosted Secrets' values, so it is run here into a scratch directory: every
// key the example lists is written, and the password is printed in the first run only. Its output is never logged.
func TestHostedSecrets_WritesEveryKeyAndPrintsThePasswordOnce(t *testing.T) {
	for _, tool := range []string{"make", "bash", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	dir := filepath.ToSlash(t.TempDir())
	env := []string{
		// Stand-in chain values, so the chain file is written too; never a testnet value.
		"DRIZZLE_CHAIN_RPC_URL=http://anvil:8545", "DRIZZLE_CHAIN_ID=31337",
		"DRIZZLE_USDC_ADDRESS=0x0000000000000000000000000000000000000001",
		"DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS=0x0000000000000000000000000000000000000002",
	}
	run := func() string {
		t.Helper()
		cmd := exec.Command("make", "-s", "--no-print-directory", "hosted-secrets", "HOSTED_SECRETS_DIR="+dir) //nolint:gosec // the test's own temp directory
		cmd.Dir = "../.."
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("make hosted-secrets: %v (output withheld: it may hold the password)", err)
		}
		return string(out)
	}
	first := run()

	written := map[string]map[string]string{}
	for _, f := range []string{"pg", "app", "edge", "chain"} {
		raw, err := os.ReadFile(filepath.Join(dir, f+".env")) //nolint:gosec // the test's own temp directory
		if err != nil {
			t.Fatalf("make hosted-secrets wrote no %s.env", f)
		}
		written[f] = map[string]string{}
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			k, v, _ := strings.Cut(l, "=")
			if v == "" {
				t.Errorf("%s.env: %s is empty", f, k)
			}
			written[f][k] = v
		}
	}
	for secret, keys := range exampleKeys(t) {
		for _, k := range keys {
			found := false
			for _, kv := range written {
				_, ok := kv[k]
				found = found || ok
			}
			if !found {
				t.Errorf("make hosted-secrets writes no %s (Secret %s)", k, secret)
			}
		}
	}

	pw, ok := strings.CutPrefix(written["app"]["DRIZZLE_DASHBOARD_OPS_AUTH"], "ops:")
	if !ok || pw == "" {
		t.Fatal("app.env: DRIZZLE_DASHBOARD_OPS_AUTH is not ops:<password>")
	}
	if !strings.HasPrefix(written["edge"]["users"], "ops:$apr1$") {
		t.Error("edge.env: users is not an ops apr1 htpasswd line")
	}
	if strings.Contains(written["edge"]["users"], pw) {
		t.Error("edge.env holds the plaintext password")
	}
	if len(written["app"]["DRIZZLE_OPS_PASSWORD"]) < 32 {
		t.Error("app.env: DRIZZLE_OPS_PASSWORD is shorter than the 32 bytes ops auth requires")
	}
	if !strings.Contains(first, pw) {
		t.Error("the first run did not print the basic-auth password")
	}
	if strings.Contains(first, written["app"]["DRIZZLE_OPS_PASSWORD"]) {
		t.Error("the first run printed the ops gRPC password")
	}
	if again := run(); again != "" {
		t.Errorf("a re-run printed %d bytes, want nothing", len(again))
	}
	app, err := os.ReadFile(filepath.Join(dir, "app.env")) //nolint:gosec // the test's own temp directory
	if err != nil || !strings.Contains(string(app), "ops:"+pw) {
		t.Error("a re-run changed app.env")
	}

	if err := os.Remove(filepath.Join(dir, "edge.env")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("make", "-s", "--no-print-directory", "hosted-secrets", "HOSTED_SECRETS_DIR="+dir) //nolint:gosec // the test's own temp directory
	cmd.Dir = "../.."
	if err := cmd.Run(); err == nil {
		t.Error("make hosted-secrets went on with app.env but no edge.env")
	}
}
