package k8s_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The Compose fallback (deploy/hosted/compose) checked without Docker: Caddy lists the same routes as the cluster's
// ingress, the overlay publishes nothing but Caddy's ports and sets the same edge controls as the cluster, and the
// nightly entry point runs every reset step in order against a stub docker. `make hosted-compose-check` runs the stack.

const (
	composeDir   = "../../deploy/hosted/compose"
	composeFile  = composeDir + "/compose.hosted.yml"
	caddyfile    = composeDir + "/Caddyfile"
	secretMarker = "FAKE-OPS-PASSWORD-MARKER" //nolint:gosec // a marker the tests plant to see whether a script prints it
	publicDomain = "localhost"
)

var (
	siteLine   = regexp.MustCompile(`^(\S+)\.\{\$DRIZZLE_DOMAIN\} \{$`)
	handleLine = regexp.MustCompile(`^handle(?: (/\S*)\*)? \{$`)
	proxyLine  = regexp.MustCompile(`^reverse_proxy (\S+:\d+)(?: \{)?$`)
	caddyImage = regexp.MustCompile(`(?m)^\s+image: (caddy:2\.\d+\.\d+)$`)
)

// caddyRoutes reads the Caddyfile in the rigid shape it is written in: one site block per host, a `handle` block per
// route (`handle /prefix/*` or a bare `handle` for /), `import control_auth` inside a control route, and one
// `reverse_proxy host:port` per route. It returns the routes as rows of the public-surface table, plus the control
// routes' upstream header rules.
func caddyRoutes(t *testing.T) (rows []string, stripsAuth map[string]bool) {
	t.Helper()
	raw, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}
	stripsAuth = map[string]bool{}
	var host, path, service string
	auth, inHandle := "public", false
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		l := strings.TrimSpace(line)
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
		case !strings.HasPrefix(line, "\t") && siteLine.MatchString(l):
			host = siteLine.FindStringSubmatch(l)[1] + "." + publicDomain
		case strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "\t\t") && handleLine.MatchString(l):
			path, auth, service, inHandle = "/", "public", "", true
			if m := handleLine.FindStringSubmatch(l); m[1] != "" {
				path = m[1]
			}
		case inHandle && l == "import control_auth":
			auth = "basic auth"
		case inHandle && proxyLine.MatchString(l):
			service = proxyLine.FindStringSubmatch(l)[1]
		case inHandle && l == "header_up -Authorization":
			stripsAuth[host+" "+path] = true
		case inHandle && l == "}" && strings.HasPrefix(line, "\t}"):
			if service == "" {
				t.Fatalf("Caddyfile: the route %s%s has no reverse_proxy", host, path)
			}
			rows = append(rows, strings.Join([]string{host, path, service, auth}, " "))
			inHandle = false
		}
	}
	return rows, stripsAuth
}

// The one path list: Caddy's routes, the k3d ingress's and the public-surface table all name the same rows, so a
// route added to one and not the others fails here.
func TestCaddyfile_ProtectsControlPaths(t *testing.T) {
	caddy, strips := caddyRoutes(t)
	want, _ := publicSurface(t)
	var ingress []string
	for _, r := range ingressRoutes(t, render(t, filepath.Join(hostedDir, "k3d"))) {
		ingress = append(ingress, r.row())
	}
	slices.Sort(caddy)
	slices.Sort(ingress)
	slices.Sort(want)
	if !slices.Equal(caddy, ingress) || !slices.Equal(caddy, want) {
		t.Errorf("the path lists differ\nCaddyfile:      %q\nk3d ingress:    %q\npublic surface: %q", caddy, ingress, want)
	}

	raw, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, row := range caddy {
		f := strings.Fields(row)
		if strings.Join(f[3:], " ") == "basic auth" && !strips[f[0]+" "+f[1]] {
			t.Errorf("route %s %s is behind basic auth but forwards the Authorization header upstream", f[0], f[1])
		}
		if f[1] != "/" && !strings.HasSuffix(f[1], "/") {
			// `/v1/acquirer` with no slash is a control path, as it is behind Traefik's PathPrefix.
			t.Errorf("route %s %s: a prefix must end in a slash, or it also matches a control path", f[0], f[1])
		}
	}
	for _, must := range []string{"basic_auth {", "import /etc/caddy/users"} {
		if !strings.Contains(text, must) {
			t.Errorf("Caddyfile has no %q: the control routes read their user from the mounted hash file", must)
		}
	}
	if strings.Contains(text, "basicauth") {
		t.Error("Caddyfile uses the deprecated basicauth directive")
	}
	if regexp.MustCompile(`(?i)\$2[aby]\$|[A-Za-z0-9+/]{40,}={0,2}`).MatchString(text) {
		t.Error("Caddyfile holds something that looks like a password hash; the hash lives in .secrets/caddy-users")
	}
	if strings.Contains(string(raw), "pour") || strings.Contains(string(raw), "recon") {
		t.Error("Caddyfile mentions pour or recon: the ops gRPC has no route")
	}
}

// composeService returns the lines of one service of a Compose file (the block under its two-space key).
func composeService(t *testing.T, path, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // the repository's own Compose files
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	inServices, in := false, false
	for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		switch {
		case l == "services:":
			inServices = true
		case inServices && l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#"):
			inServices, in = false, false
		case inServices && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && strings.HasSuffix(strings.TrimSpace(l), ":") && !strings.HasPrefix(strings.TrimSpace(l), "#"):
			in = strings.TrimSuffix(strings.TrimSpace(l), ":") == name
		case in:
			out = append(out, strings.TrimSpace(l))
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s has no service %s", path, name)
	}
	return out
}

// publishedPorts lists every `ports:` entry of a Compose file with the service that holds it.
func publishedPorts(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // the repository's own Compose files
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	service, inPorts := "", false
	for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trim := strings.TrimSpace(l)
		indent := len(l) - len(strings.TrimLeft(l, " "))
		switch {
		case trim == "" || strings.HasPrefix(trim, "#"):
		case indent == 2 && strings.HasSuffix(trim, ":"):
			service, inPorts = strings.TrimSuffix(trim, ":"), false
		case indent == 4 && trim == "ports:":
			inPorts = true
		case inPorts && indent == 6 && strings.HasPrefix(trim, "- "):
			out[service] = append(out[service], strings.Trim(strings.TrimPrefix(trim, "- "), `"`))
		default:
			inPorts = false
		}
	}
	return out
}

func TestComposeFallback_PublishesOnlyCaddysPorts(t *testing.T) {
	files, err := filepath.Glob("../../deploy/compose/compose.*.yml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Compose files: %v", err)
	}
	files = append(files, composeFile)
	for _, f := range files {
		for service, ports := range publishedPorts(t, f) {
			for _, p := range ports {
				switch {
				case service == "caddy":
					if !strings.Contains(p, ":80") && !strings.Contains(p, ":443") {
						t.Errorf("%s: caddy publishes %s, want only 80 and 443", f, p)
					}
				case !strings.HasPrefix(p, "127.0.0.1:"):
					t.Errorf("%s: service %s publishes %s on every interface", f, service, p)
				}
			}
		}
	}
	if len(publishedPorts(t, composeFile)["caddy"]) < 2 {
		t.Error("compose.hosted.yml: caddy publishes no HTTP and HTTPS port")
	}
	raw, err := os.ReadFile(composeFile)
	if err != nil {
		t.Fatal(err)
	}
	if m := caddyImage.FindSubmatch(raw); m == nil {
		t.Error("compose.hosted.yml: caddy's image is not pinned to a 2.x.y tag")
	}
}

// The overlay sets the controls edge/services.yaml and edge/grafana.yaml set on the cluster.
func TestComposeFallback_SetsTheClusterEdgeControls(t *testing.T) {
	has := func(service string, entries ...string) {
		t.Helper()
		block := strings.Join(composeService(t, composeFile, service), "\n")
		for _, e := range entries {
			if !strings.Contains(block, e) {
				t.Errorf("compose.hosted.yml: service %s lacks %q", service, e)
			}
		}
	}
	for _, svc := range []string{"pour", "recon", "dashboard"} {
		has(svc, "DRIZZLE_OPS_USER: ${DRIZZLE_OPS_USER:?", "DRIZZLE_OPS_PASSWORD: ${DRIZZLE_OPS_PASSWORD:?")
	}
	has("pour", `DRIZZLE_OPS_AUTH_REQUIRED: "1"`)
	has("recon", `DRIZZLE_OPS_AUTH_REQUIRED: "1"`)
	has("dashboard", "DRIZZLE_DASHBOARD_OPS_AUTH: ${DRIZZLE_DASHBOARD_OPS_AUTH:?")
	has("accounts-api", `DRIZZLE_TRUST_FORWARDED_FOR: "1"`, "DRIZZLE_TRUSTED_PROXIES: ${DRIZZLE_COMPOSE_SUBNET")
	// Empty turns payouts off; otherwise the dev key compose.services.yml defaults to would sign.
	has("network-sim", "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS: ${DRIZZLE_NETWORK_SIM_MERCHANT_KEYS:?", "SHOP30000000001=https://shop.${DRIZZLE_DOMAIN", `DRIZZLE_NETWORK_SIM_SETTLEMENT_KEY: ""`)
	// drizzlectl's chain RPC default is 127.0.0.1, which inside the seed container is the container itself.
	has("seed", "DRIZZLE_CHAIN_RPC_URL: ${DRIZZLE_CHAIN_RPC_URL:-http://anvil:8545}")
	has("grafana", `GF_AUTH_DISABLE_LOGIN_FORM: "true"`, `GF_AUTH_BASIC_ENABLED: "false"`, `GF_USERS_ALLOW_SIGN_UP: "false"`)

	raw, err := os.ReadFile(composeFile)
	if err != nil {
		t.Fatal(err)
	}
	// The trusted proxies are the network's own subnet, pinned in this file, so accounts-api never trusts a guess.
	if !strings.Contains(string(raw), "- subnet: ${DRIZZLE_COMPOSE_SUBNET") {
		t.Error("compose.hosted.yml does not pin the default network's subnet")
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if m := regexp.MustCompile(`(PASSWORD|SECRET|_KEY|_KEYS|_PIN|_AUTH): ([^$\s"].*)$`).FindStringSubmatch(line); m != nil {
			t.Errorf("compose.hosted.yml holds a literal secret value: %s", strings.TrimSpace(line))
		}
	}
}

// secretsDir is a scratch directory with fake pg.env and app.env whose values carry a marker, so a script that prints a
// secret value is caught.
func secretsDir(t *testing.T) string {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	files := map[string]string{
		"pg.env":  "DRIZZLE_PG_PASSWORD=" + secretMarker + "-PG\n",
		"app.env": "DRIZZLE_OPS_USER=ops\nDRIZZLE_OPS_PASSWORD=" + secretMarker + "-OPS\nDRIZZLE_DASHBOARD_OPS_AUTH=ops:" + secretMarker + "\n",
	}
	for name, content := range files {
		if err := os.WriteFile(dir+"/"+name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// shell runs `sh script args...` and returns its output.
func shell(t *testing.T, env []string, script string, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...) //nolint:gosec // the repository's script
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// jobHours reads each CronJob's hour of the k3d render, by name, and the reset's confirm value.
func clusterJobs(t *testing.T) (hours map[string]int, confirm string) {
	t.Helper()
	hours = map[string]int{}
	for _, d := range docs(render(t, filepath.Join(hostedDir, "k3d"))) {
		body := strings.Join(d.lines, "\n")
		if d.kind == "ConfigMap" && strings.HasPrefix(d.name, "demo-reset-") {
			if m := regexp.MustCompile(`(?m)^  DRIZZLE_DEMO_RESET_EXPECT: (\S+)$`).FindStringSubmatch(body); m != nil {
				confirm = m[1]
			}
		}
		if d.kind == "CronJob" {
			if m := regexp.MustCompile(`(?m)^  schedule: "?([^"\n]+)"?$`).FindStringSubmatch(body); m != nil {
				hours[d.name] = hour(m[1])
			}
		}
	}
	if confirm == "" || hours["demo-reset"] < 0 || hours["demo-load"] < 0 {
		t.Fatalf("the k3d render has no demo-reset confirm value or schedules: %q %v", confirm, hours)
	}
	return hours, confirm
}

// The rendered cron lines run the nightly entry point at the CronJobs' hours, with the confirm value the cluster's
// ConfigMap expects, and the dry run lists every step and prints no secret.
func TestComposeFallback_CronLinesRunTheResetScript(t *testing.T) {
	hours, confirm := clusterJobs(t)
	dir := secretsDir(t)
	out, err := shell(t, []string{"HOSTED_SECRETS_DIR=" + dir, "DRIZZLE_DOMAIN=" + publicDomain, "DRIZZLE_COMPOSE_SUBNET=10.9.0.0/24"}, composeDir+"/install.sh", "--dry-run")
	if err != nil {
		t.Fatalf("install.sh --dry-run: %v\n%s", err, out)
	}
	if strings.Contains(out, secretMarker) {
		t.Error("install.sh --dry-run printed a secret value")
	}
	var steps []string
	for _, l := range strings.Split(out, "\n") {
		if m := regexp.MustCompile(`^step \d+: (.*)$`).FindStringSubmatch(l); m != nil {
			steps = append(steps, m[1])
		}
	}
	wantSteps := []string{
		"check the host tools", "write the Secrets", "write the dev certificates", "hash the basic-auth password for Caddy",
		"start the chain stack", "build and start the stack behind Caddy", "seed Ada's story", "install the cron lines",
	}
	if !slices.Equal(steps, wantSteps) {
		t.Errorf("install.sh --dry-run steps\n got: %q\nwant: %q", steps, wantSteps)
	}

	_, block, ok := strings.Cut(out, "# BEGIN drizzle-demo")
	block, _, ok2 := strings.Cut(block, "# END drizzle-demo")
	if !ok || !ok2 {
		t.Fatalf("the dry run prints no cron block:\n%s", out)
	}
	cronLine := regexp.MustCompile(`^(\d+) (\d+) \* \* \* (.*)$`)
	found := map[string]string{}
	for _, l := range strings.Split(block, "\n") {
		m := cronLine.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		job := "demo-reset"
		if strings.Contains(m[3], "nightly.sh load") {
			job = "demo-load"
		}
		if h, _ := strconv.Atoi(m[2]); h != hours[job] || m[1] != "0" {
			t.Errorf("%s runs at minute %s hour %s, want 0 %d like the CronJob", job, m[1], m[2], hours[job])
		}
		found[job] = m[3]
	}
	reset, load := found["demo-reset"], found["demo-load"]
	if reset == "" || load == "" {
		t.Fatalf("the cron block has %d lines, want the reset and the load:\n%s", len(found), block)
	}
	script := regexp.MustCompile(`sh (?:[A-Za-z]:)?/\S*/deploy/hosted/compose/nightly\.sh (reset|load)`)
	if !strings.Contains(reset, "DRIZZLE_DEMO_RESET_CONFIRM="+confirm+" ") {
		t.Errorf("the reset line does not set DRIZZLE_DEMO_RESET_CONFIRM=%s: %s", confirm, reset)
	}
	for job, line := range map[string]string{"reset": reset, "load": load} {
		if m := script.FindStringSubmatch(line); m == nil || m[1] != job || !strings.Contains(line, "flock -n ") {
			t.Errorf("the %s line does not run nightly.sh %s under flock by absolute path: %s", job, job, line)
		}
	}
	if !strings.Contains(block, "CRON_TZ=UTC") {
		t.Error("the cron block does not pin CRON_TZ=UTC: the times are UTC")
	}
	// The nightly run must compute the Compose configuration the install did, from cron's bare environment.
	for _, want := range []string{"DRIZZLE_DOMAIN=" + publicDomain, "HOSTED_SECRETS_DIR=" + dir, "DRIZZLE_COMPOSE_SUBNET=10.9.0.0/24"} {
		if !strings.Contains(block, want+"\n") {
			t.Errorf("the cron block does not set %s", want)
		}
	}
	if strings.Contains(load, "DRIZZLE_DEMO_RESET_CONFIRM") {
		t.Error("the load line carries the reset's confirm value")
	}

	// nightly.sh itself holds the other half of the guard, the value the cluster keeps in its ConfigMap.
	raw, err := os.ReadFile(composeDir + "/nightly.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "DRIZZLE_DEMO_RESET_EXPECT="+confirm) {
		t.Errorf("nightly.sh does not set DRIZZLE_DEMO_RESET_EXPECT=%s, the cluster's value", confirm)
	}
}

func TestComposeFallback_InstallWithoutCron(t *testing.T) {
	out, err := shell(t, []string{"HOSTED_SECRETS_DIR=" + secretsDir(t)}, composeDir+"/install.sh", "--dry-run", "--no-cron")
	if err != nil {
		t.Fatalf("install.sh --dry-run --no-cron: %v\n%s", err, out)
	}
	if strings.Contains(out, "# BEGIN drizzle-demo") || strings.Contains(out, "crontab") {
		t.Errorf("--no-cron still plans the cron lines:\n%s", out)
	}
	if out, err := shell(t, nil, composeDir+"/install.sh", "--bogus"); err == nil {
		t.Errorf("install.sh accepted an unknown flag: %s", out)
	}
}

// nightlyRun runs nightly.sh with stub docker, curl and id-free stubs on PATH, each logging its arguments and stdin to
// one file. The stub docker answers the Temporal count with an empty namespace, and the stub curl answers Kafka Connect
// with one connector that is stopped and running.
func nightlyRun(t *testing.T, mode string, env ...string) (string, error) {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	log := dir + "/calls.log"
	stubs := map[string]string{
		"docker": "#!/bin/sh\n{ echo \"docker $*\"; cat; } >>'" + log + "'\ncase \"$*\" in *' workflow count'*) echo 'Total: 0' ;; esac\n",
		"curl": "#!/bin/sh\necho \"curl $*\" >>'" + log + "'\ncase \"$*\" in\n" +
			"*/status*) echo '{\"connector\":{\"state\":\"STOPPED\"},\"tasks\":[{\"state\":\"RUNNING\"}]}' ;;\n" +
			"*' -X '*) ;;\n*/connectors) echo '[\"outbox-ledger\"]' ;;\nesac\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // a stub in the test's temp directory
			t.Fatal(err)
		}
	}
	state := filepath.ToSlash(t.TempDir())
	base := []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOSTED_SECRETS_DIR=" + secretsDir(t),
		"DRIZZLE_DEMO_WAIT_TRIES=1", "DRIZZLE_DEMO_RESET_CONFIRM=", "DRIZZLE_DEMO_STATE_DIR=" + state,
	}
	out, err := shell(t, append(base, env...), composeDir+"/nightly.sh", mode)
	calls, _ := os.ReadFile(log) //nolint:gosec // the test's own temp directory
	if err != nil {
		t.Logf("nightly.sh %s: %s", mode, out)
	}
	return string(calls), err
}

func TestComposeFallback_NightlyResetRefusesWithoutConfirm(t *testing.T) {
	_, confirm := clusterJobs(t)
	for name, env := range map[string][]string{
		"no confirm":    nil,
		"wrong confirm": {"DRIZZLE_DEMO_RESET_CONFIRM=" + confirm + "x"},
	} {
		calls, err := nightlyRun(t, "reset", env...)
		if err == nil {
			t.Errorf("%s: nightly.sh reset succeeded", name)
		}
		if calls != "" {
			t.Errorf("%s: nightly.sh reset called a tool before refusing:\n%s", name, calls)
		}
	}
}

// Every reset step runs, in the order the CronJob runs them, through Compose: connectors out, services stopped, only the
// demo databases dropped, Temporal emptied, then the migrations, the connectors and the services back, and the seed.
func TestComposeFallback_NightlyResetRunsEveryStepInOrder(t *testing.T) {
	_, confirm := clusterJobs(t)
	calls, err := nightlyRun(t, "reset", "DRIZZLE_DEMO_RESET_CONFIRM="+confirm)
	if err != nil {
		t.Fatalf("nightly.sh reset: %v", err)
	}
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "docker ") && (!strings.Contains(l, "compose.hosted.yml") || !strings.Contains(l, "app.env") || !strings.Contains(l, "pg.env")) {
			t.Errorf("a docker call without the hosted overlay and the Secrets' env files: %s", l)
		}
	}
	order := []string{
		"curl -fsS -X PUT http://127.0.0.1:19083/connectors/outbox-ledger/stop",
		"curl -fsS -X DELETE http://127.0.0.1:19083/connectors/outbox-ledger/offsets",
		"curl -fsS -X DELETE http://127.0.0.1:19083/connectors/outbox-ledger",
		" stop ledger policy accounts-api card-auth network-sim bank-sim pour signer treasury recon",
		" exec -T postgres psql -U drizzle -d postgres -v ON_ERROR_STOP=1",
		"--entrypoint temporal temporal-namespace workflow count",
		" run --rm -T --no-deps migrate",
		" run --rm -T --no-deps connectors",
		" up -d --wait ledger policy accounts-api card-auth network-sim bank-sim pour signer treasury recon",
		" --profile seed run --rm -T --no-deps seed",
	}
	at := -1
	for _, want := range order {
		i := strings.Index(calls[max(at, 0):], want)
		if i < 0 {
			t.Fatalf("no call %q after the previous step; calls:\n%s", want, calls)
		}
		at = max(at, 0) + i + len(want)
	}
	// The databases dropped are exactly the init script's.
	dropped := regexp.MustCompile(`(?m)^drop database (?:if exists )?([a-z_][a-z0-9_]*)\b`).FindAllStringSubmatch(calls, -1)
	var names []string
	for _, m := range dropped {
		names = append(names, m[1])
	}
	slices.Sort(names)
	if want := demoDatabases(t); !slices.Equal(names, want) {
		t.Errorf("dropped %q, want exactly the init script's %q", names, want)
	}
}

func TestComposeFallback_NightlyLoadTapsOnTheHost(t *testing.T) {
	state := filepath.ToSlash(t.TempDir())
	if err := os.WriteFile(state+"/ada.env", []byte("PASSWORD=ab12\nCARD_NUMBER=9999420000000001\nCARD_EXPIRY=1229\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls, err := nightlyRun(t, "load", "DRIZZLE_DEMO_STATE_DIR="+state, "DRIZZLE_LOAD_SECONDS=1")
	if err != nil {
		t.Fatalf("nightly.sh load: %v", err)
	}
	if !strings.Contains(calls, "http://127.0.0.1:8091/v1/load") {
		t.Errorf("the load did not post to network-sim's loopback port:\n%s", calls)
	}
	if strings.Contains(calls, "9999420000000001") {
		t.Error("the card number reached curl's arguments")
	}
}
