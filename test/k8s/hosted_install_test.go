package k8s_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The VM install (deploy/hosted/install) checked without a host: every external command is a stub on PATH that appends
// its arguments (and, for the ones that take a manifest or SQL on stdin, the input) to a log. The scripts are run only
// here, never against a real machine.

const (
	installDir = "../../deploy/hosted/install"
	// secretSentinel stands in for every secret value: it must never reach a script's output or a command line.
	secretSentinel = "never-print-this-value"
)

// stubScript logs its call as "CALL <name> <args>" and its stdin as "IN: <line>" when it takes one, then answers like the
// real tool for the few calls the scripts depend on. KUBECTL stubs read fixtures named after the last argument's directory.
const stubScript = `#!/bin/sh
name=$(basename "$0")
echo "CALL $name $*" >>"$STUB_LOG"
for a in "$@"; do last=$a; done
case " $* " in
*" kustomize "*)
	cat "$STUB_FIXTURES/$(basename "$last").yaml"; exit 0 ;;
esac
case "$*" in
*"get secret "*)
	[ -z "$STUB_API_ERROR" ] || { echo "error: the server is not reachable" >&2; exit 1; }
	sec=""; prev=""
	for a in "$@"; do [ "$prev" = secret ] && sec=$a; prev=$a; done
	case " $STUB_EXISTING " in *" $sec "*) echo "secret/$sec" ;; esac
	exit 0 ;;
*"create secret"*) echo "kind: Secret # from a stub" ;;
*"apply -f -"* | *"exec -i"*) sed 's/^/IN: /' >>"$STUB_LOG" ;;
esac
case "$name $*" in
"make"*"hosted-image-names"*) echo "drizzle-and-pour-ledger:latest drizzle-and-pour-pour:latest" ;;
"docker save -o "*) : >"$3" ;;
"uname -m") echo aarch64 ;;
"id -u") echo 0 ;;
"df "*) printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nstub 99999999 1 99999999 1%% /\n' ;;
"curl "*) # curl -fsSL -o FILE URL
	out=""; prev=""
	for a in "$@"; do [ "$prev" = -o ] && out=$a; prev=$a; done
	cat "$STUB_DOWNLOAD" >"$out" ;;
esac
exit 0
`

type sandbox struct {
	t        *testing.T
	dir      string // the test's temp directory, slash-separated
	stubs    string
	log      string
	fixtures string
	env      []string
}

// newSandbox puts a stub for each tool on PATH and returns the environment the scripts run in.
func newSandbox(t *testing.T, tools ...string) *sandbox {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	dir := filepath.ToSlash(t.TempDir())
	sb := &sandbox{t: t, dir: dir, stubs: dir + "/stubs", log: dir + "/calls.log", fixtures: dir + "/fixtures"}
	for _, d := range []string{sb.stubs, sb.fixtures} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // the test's temp directory
			t.Fatal(err)
		}
	}
	for _, tool := range tools {
		sb.write(sb.stubs+"/"+tool, stubScript, 0o755)
	}
	sb.write(sb.log, "", 0o644)
	// The "downloaded" k3s is the stub itself, installed under the name k3s, so it answers the apply step's kubectl calls.
	sb.write(dir+"/download", stubScript, 0o755)
	sb.env = append(os.Environ(),
		"PATH="+sb.stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_LOG="+sb.log, "STUB_FIXTURES="+sb.fixtures, "STUB_DOWNLOAD="+dir+"/download", "STUB_EXISTING=")
	return sb
}

func (sb *sandbox) write(path, content string, mode os.FileMode) {
	sb.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // the test's temp directory
		sb.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil { //nolint:gosec // a stub or fixture in the test's temp directory
		sb.t.Fatal(err)
	}
}

// run runs `sh script args...` with the sandbox environment plus extra, and returns the combined output and the log.
func (sb *sandbox) run(script string, extra []string, args ...string) (out, calls string, err error) {
	sb.t.Helper()
	cmd := exec.Command("sh", append([]string{script}, args...)...) //nolint:gosec // the repository's script
	cmd.Env = append(slices.Clone(sb.env), extra...)
	raw, err := cmd.CombinedOutput()
	logged, _ := os.ReadFile(sb.log) //nolint:gosec // the test's own temp directory
	return string(raw), string(logged), err
}

func (sb *sandbox) setEnv(kv ...string) { sb.env = append(sb.env, kv...) }

// index is the position of the first log line that has the prefix, or -1.
func index(lines []string, prefix string) int {
	return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

func lastIndex(lines []string, want string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == want {
			return i
		}
	}
	return -1
}

func inOrder(t *testing.T, calls string, prefixes ...string) {
	t.Helper()
	lines := strings.Split(calls, "\n")
	last := -1
	for _, p := range prefixes {
		i := index(lines, p)
		if i < 0 {
			t.Errorf("no call %q in:\n%s", p, calls)
			return
		}
		if i < last {
			t.Errorf("call %q came before an earlier step's call; log:\n%s", p, calls)
		}
		last = i
	}
}

func steps(out string) []string {
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^step \d+/\d+ ([a-z0-9-]+)`).FindAllStringSubmatch(out, -1) {
		names = append(names, m[1])
	}
	return names
}

// --- install-k3s.sh ---

var installTools = []string{"curl", "apt-get", "systemctl", "git", "make", "docker", "uname", "id", "df", "modprobe"}

// installSandbox prepares the host facts the preflight reads and the environment the install gets.
func installSandbox(t *testing.T, tools ...string) *sandbox {
	t.Helper()
	sb := newSandbox(t, tools...)
	sb.write(sb.dir+"/os-release", "ID=ubuntu\n", 0o644)
	sb.write(sb.dir+"/meminfo", "MemTotal:       24000000 kB\n", 0o644)
	sb.write(sb.dir+"/home/secrets/app.env", "DRIZZLE_OPS_PASSWORD="+secretSentinel+"\n", 0o600)
	sb.setEnv("OS_RELEASE="+sb.dir+"/os-release", "MEMINFO="+sb.dir+"/meminfo", "DISK_PATH="+sb.dir,
		"DEMO_HOME="+sb.dir+"/home", "BIN_DIR="+sb.dir+"/bin", "SYSTEMD_DIR="+sb.dir+"/systemd",
		"DOMAIN=example.test", "DRIZZLE_REF=v1", "ALLOWANCE_REF=v2", "SHOP3_REF=v3", "DRIZZLE_PG_PASSWORD="+secretSentinel)
	return sb
}

func installFiles(t *testing.T, sb *sandbox) []string {
	t.Helper()
	entries, err := os.ReadDir(sb.dir + "/bin")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestInstallScript_DryRunListsEverySteps(t *testing.T) {
	sb := installSandbox(t, installTools...)
	out, calls, err := sb.run(installDir+"/install-k3s.sh", []string{"DRY_RUN=1"})
	if err != nil {
		t.Fatalf("install-k3s.sh: %v\n%s", err, out)
	}
	want := []string{"preflight", "k3s-download", "k3s-verify", "k3s-install", "docker", "repos", "images", "import", "apply"}
	if got := steps(out); !slices.Equal(got, want) {
		t.Errorf("the dry run lists steps %q, want %q in this order\n%s", got, want, out)
	}
	for _, must := range []string{"v1.35.5+k3s1", "example.test", "drizzle-and-pour v1", "allowance v2", "shop3 v3", "k3s ctr images import", "apply.sh", "make hosted-images"} {
		if !strings.Contains(out, must) {
			t.Errorf("the dry run does not say %q:\n%s", must, out)
		}
	}
	if calls != "" {
		t.Errorf("the dry run ran commands:\n%s", calls)
	}
	if files := installFiles(t, sb); len(files) != 0 {
		t.Errorf("the dry run installed %q", files)
	}
}

func TestInstallScript_RefusesUnverifiedK3sBinary(t *testing.T) {
	sb := installSandbox(t, installTools...)
	sb.write(sb.dir+"/download", "not the pinned k3s\n", 0o755)
	out, calls, err := sb.run(installDir+"/install-k3s.sh", nil)
	if err == nil {
		t.Fatalf("install-k3s.sh accepted a binary with the wrong checksum:\n%s", out)
	}
	if !strings.Contains(out, "refusing to install") {
		t.Errorf("the refusal does not say so:\n%s", out)
	}
	if index(strings.Split(calls, "\n"), "CALL curl") < 0 {
		t.Errorf("the script did not even try the download:\n%s", calls)
	}
	// After the verify step nothing else may run: no package, no unit, no checkout, no build.
	for _, later := range []string{"CALL systemctl", "CALL apt-get", "CALL git", "CALL make", "CALL docker", "CALL k3s"} {
		if index(strings.Split(calls, "\n"), later) >= 0 {
			t.Errorf("%q ran after the checksum failed:\n%s", later, calls)
		}
	}
	if files := installFiles(t, sb); len(files) != 0 {
		t.Errorf("the unverified binary was installed: %q", files)
	}
	if _, err := os.Stat(sb.dir + "/systemd/k3s.service"); err == nil {
		t.Error("the unit was written for an unverified binary")
	}
}

func TestInstallScript_RefusesAHostItCannotUse(t *testing.T) {
	cases := map[string]struct{ stub, answer, want string }{
		"not arm64": {"uname", "x86_64", "want arm64"},
		"not root":  {"id", "1000", "run as root"},
	}
	for name, c := range cases {
		sb := installSandbox(t, installTools...)
		sb.write(sb.stubs+"/"+c.stub, "#!/bin/sh\necho "+c.answer+"\n", 0o755)
		out, calls, err := sb.run(installDir+"/install-k3s.sh", nil)
		if err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%s: err %v, output %q, want a refusal saying %q", name, err, out, c.want)
		}
		if index(strings.Split(calls, "\n"), "CALL curl") >= 0 {
			t.Errorf("%s: the download started although the preflight refused:\n%s", name, calls)
		}
	}
	sb := installSandbox(t, installTools...)
	sb.write(sb.dir+"/meminfo", "MemTotal:       2000000 kB\n", 0o644)
	if out, _, err := sb.run(installDir+"/install-k3s.sh", nil); err == nil || !strings.Contains(out, "of memory") {
		t.Errorf("a 2 GB host: err %v, output %q, want a memory refusal", err, out)
	}
}

// Every path that prints (the dry run and each refusal) runs with the sentinel in the environment and in the secret
// files the install must not read; it may appear nowhere in the output or in a command line.
func TestInstallScript_PrintsNoSecrets(t *testing.T) {
	scenarios := []struct {
		name  string
		extra []string
		setup func(*sandbox)
	}{
		{name: "dry run", extra: []string{"DRY_RUN=1"}},
		{name: "bad checksum", setup: func(sb *sandbox) { sb.write(sb.dir+"/download", "wrong\n", 0o755) }},
		{name: "no domain", extra: []string{"DOMAIN="}},
		{name: "no ref", extra: []string{"DRIZZLE_REF="}},
		{name: "no hash file", extra: []string{"K3S_SHA256_FILE=/nonexistent"}},
	}
	for _, sc := range scenarios {
		sb := installSandbox(t, installTools...)
		sb.write(sb.dir+"/home/secrets/pg.env", "DRIZZLE_PG_PASSWORD="+secretSentinel+"\n", 0o600)
		if sc.setup != nil {
			sc.setup(sb)
		}
		out, calls, _ := sb.run(installDir+"/install-k3s.sh", sc.extra)
		if strings.Contains(out, secretSentinel) || strings.Contains(calls, secretSentinel) {
			t.Errorf("%s: a secret reached the output or a command line:\n%s\n%s", sc.name, out, calls)
		}
	}
	for _, script := range []string{"install-k3s.sh", "apply.sh", "deploy.sh"} {
		raw, err := os.ReadFile(installDir + "/" + script) //nolint:gosec // the repository's script
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?m)^\s*set -[a-z]*x`).Match(raw) {
			t.Errorf("%s turns tracing on, which would print every command with its arguments", script)
		}
	}
}

func TestInstallScript_RunsEveryStepInOrder(t *testing.T) {
	sb := installSandbox(t, installTools...)
	// The "download" is a stub kubectl, so the installed k3s answers the apply step's calls too.
	sha := sb.dir + "/sha.txt"
	cmd := exec.Command("sha256sum", sb.dir+"/download") //nolint:gosec // the test's own stub file
	raw, err := cmd.Output()
	if err != nil {
		t.Skipf("sha256sum: %v", err)
	}
	sb.write(sha, strings.Fields(string(raw))[0]+"  k3s-arm64\n", 0o644)
	applyFixtures(sb)
	secretsFixtures(sb, sb.dir+"/home/secrets")
	// The stub git leaves no checkout, so the apply script is put where a checkout of Drizzle would have it.
	applyScript, err := os.ReadFile(installDir + "/apply.sh") //nolint:gosec // the repository's script
	if err != nil {
		t.Fatal(err)
	}
	sb.write(sb.dir+"/home/repos/drizzle-and-pour/deploy/hosted/install/apply.sh", string(applyScript), 0o755)
	sb.setEnv("K3S_SHA256_FILE="+sha, "APPLY_TIMEOUT=1s")
	out, calls, err := sb.run(installDir+"/install-k3s.sh", nil)
	if err != nil {
		t.Fatalf("install-k3s.sh: %v\n%s\n%s", err, out, calls)
	}
	if got, want := steps(out)[:9], []string{"preflight", "k3s-download", "k3s-verify", "k3s-install", "docker", "repos", "images", "import", "apply"}; !slices.Equal(got, want) {
		t.Errorf("ran steps %q, want %q", got, want)
	}
	inOrder(t, calls,
		"CALL curl ", "CALL systemctl restart k3s", "CALL apt-get -o DPkg::Lock::Timeout=600 install", "CALL systemctl enable --now docker", "CALL git -C "+sb.dir+"/home/repos/drizzle-and-pour fetch",
		"CALL make -C "+sb.dir+"/home/repos/drizzle-and-pour hosted-images", "CALL make -C "+sb.dir+"/home/repos/allowance images", "CALL make -C "+sb.dir+"/home/repos/shop3 image",
		"CALL docker save -o ", "CALL k3s ctr -n k8s.io images import ", "CALL k3s kubectl wait --for=create", "CALL k3s kubectl apply --dry-run=server", "CALL k3s kubectl -n drizzle rollout restart deployment/shop3")
	for _, want := range []string{"fetch -q --depth 1 origin v1", "fetch -q --depth 1 origin v2", "fetch -q --depth 1 origin v3",
		"images IMAGE_TAG=latest IMAGE_PLATFORM=linux/arm64", "allowance-gateway:latest shop3:latest", "drizzle-and-pour-ledger:latest"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call with %q:\n%s", want, calls)
		}
	}
	if strings.Contains(out+calls, "CALL k3s kubectl -n drizzle create secret generic drizzle-app --from-literal") {
		t.Error("a Secret was created from a literal")
	}
	if files := installFiles(t, sb); !slices.Contains(files, "k3s") || !slices.Contains(files, "kubectl") {
		t.Errorf("installed %q, want k3s and kubectl", files)
	}
	unit, err := os.ReadFile(sb.dir + "/systemd/k3s.service") //nolint:gosec // the test's temp directory
	if err != nil || !strings.Contains(string(unit), "ExecStart="+sb.dir+"/bin/k3s server") {
		t.Errorf("unit %q, %v", unit, err)
	}
}

func TestInstallScript_PinsK3sFromTheReleaseFile(t *testing.T) {
	raw, err := os.ReadFile(installDir + "/k3s-sha256sum-arm64.txt") //nolint:gosec // the repository's file
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}  k3s-arm64\n$`).Match(raw) {
		t.Errorf("k3s-sha256sum-arm64.txt is %q, want the one k3s-arm64 line of the release's sha256sum-arm64.txt", raw)
	}
	script, err := os.ReadFile(installDir + "/install-k3s.sh") //nolint:gosec // the repository's script
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "K3S_VERSION=${K3S_VERSION:-v1.35.5+k3s1}") {
		t.Error("install-k3s.sh does not pin v1.35.5+k3s1, the version k3d runs")
	}
	if strings.Contains(string(script), "get.k3s.io") && regexp.MustCompile(`(?m)^[^#]*get\.k3s\.io`).Match(script) {
		t.Error("install-k3s.sh runs something from get.k3s.io, which is not pinned")
	}
}

// --- apply.sh ---

var applyTools = []string{"kubectl", "openssl"}

const (
	fixtureHosted = "apiVersion: traefik.io/v1alpha1\nkind: IngressRoute\nmetadata:\n  name: dashboard\nspec:\n  routes:\n    - match: Host(`drizzle.localhost`)\n" +
		"    - match: Host(`accounts.drizzle.localhost`)\n---\nkind: Deployment\nenv:\n  - name: KAFKA_CONTROLLER_QUORUM_VOTERS\n    value: 1@localhost:9093\n" +
		"  - name: DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS\n    value: SHOP30000000001=https://shop.localhost\n"
	fixtureAllowance = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: allowance-config\ndata:\n  ALLOWANCE_PUBLIC_URL: https://allowance.localhost\n" +
		"  ALLOWANCE_ISSUER_DRIZZLE_URL: https://accounts.drizzle.localhost\n---\nkind: Ingress\nspec:\n  rules:\n    - host: allowance.localhost\n"
	fixtureShop3 = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shop3-config\ndata:\n  SHOP3_ENV: hosted\n  SHOP3_ACQUIRER_BROWSER_URL: REPLACE_ME\n" +
		"  SHOP3_ACQUIRER_URL: REPLACE_ME\n  SHOP3_PUBLIC_URL: REPLACE_ME\n"
)

func applyFixtures(sb *sandbox) {
	sb.write(sb.fixtures+"/hosted.yaml", fixtureHosted, 0o644)
	sb.write(sb.fixtures+"/k3d.yaml", fixtureHosted, 0o644)
	sb.write(sb.fixtures+"/allowance.yaml", fixtureAllowance, 0o644)
	sb.write(sb.fixtures+"/shop3.yaml", fixtureShop3, 0o644)
}

// secretsFixtures writes the files make hosted-secrets and make certs write, each value the sentinel.
func secretsFixtures(sb *sandbox, dir string) {
	for _, f := range []string{"pg.env", "app.env", "edge.env", "chain.env"} {
		content := "SOME_KEY=" + secretSentinel + "\n"
		if f == "app.env" {
			content += "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=SHOP30000000001=" + secretSentinel + "-merchant\n"
		}
		sb.write(dir+"/"+f, content, 0o600)
	}
	for _, f := range []string{"ca", "signer", "signer-key", "treasury", "treasury-key"} {
		sb.write(dir+"/certs/"+f+".pem", secretSentinel+"\n", 0o600)
	}
}

// applySandbox returns a sandbox with the secrets, certificates and checkouts apply.sh reads, and its environment.
func applySandbox(t *testing.T) *sandbox {
	t.Helper()
	sb := newSandbox(t, applyTools...)
	applyFixtures(sb)
	secretsFixtures(sb, sb.dir+"/secrets")
	sb.setEnv("KUBECTL=sh "+sb.stubs+"/kubectl", "SECRETS_DIR="+sb.dir+"/secrets", "CERTS_DIR="+sb.dir+"/secrets/certs",
		"HOSTED_DOMAIN=example.test", "ALLOWANCE_DIR="+sb.dir+"/allowance", "SHOP3_DIR="+sb.dir+"/shop3", "APPLY_TIMEOUT=1s")
	return sb
}

func appliedManifests(calls string) string {
	var b strings.Builder
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "IN: ") {
			b.WriteString(strings.TrimPrefix(l, "IN: ") + "\n")
		}
	}
	return b.String()
}

func TestApplyScript_DryRunListsEverySteps(t *testing.T) {
	sb := applySandbox(t)
	out, calls, err := sb.run(installDir+"/apply.sh", []string{"DRY_RUN=1", "APPS=allowance shop3"})
	if err != nil {
		t.Fatalf("apply.sh: %v\n%s", err, out)
	}
	if got, want := steps(out), []string{"crds", "secrets", "drizzle", "allowance", "shop3", "ready"}; !slices.Equal(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
	if calls != "" || strings.Contains(out, secretSentinel) {
		t.Errorf("the dry run called a tool or printed a secret:\n%s\n%s", out, calls)
	}
	out, _, err = sb.run(installDir+"/apply.sh", []string{"DRY_RUN=1", "APPS=", "HOSTED_DOMAIN="})
	if err != nil || !slices.Equal(steps(out), []string{"crds", "secrets", "drizzle", "ready"}) {
		t.Errorf("k3d's steps (no apps): %v, %q", err, steps(out))
	}
}

func TestApplyScript_ReplacesOnlyTheHostSuffix(t *testing.T) {
	sb := applySandbox(t)
	if out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=allowance shop3"}); err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	calls, _ := os.ReadFile(sb.log) //nolint:gosec // the test's temp directory
	applied := appliedManifests(string(calls))
	for _, want := range []string{"Host(`drizzle.example.test`)", "accounts.drizzle.example.test", "1@localhost:9093", "SHOP30000000001=https://shop.example.test",
		"host: allowance.example.test", "https://allowance.example.test", "SHOP3_PUBLIC_URL: https://shop.example.test",
		"SHOP3_ACQUIRER_URL: https://network.drizzle.example.test", "SHOP3_ACQUIRER_BROWSER_URL: https://network.drizzle.example.test", "host: shop.example.test"} {
		if !strings.Contains(applied, want) {
			t.Errorf("the applied manifests lack %q:\n%s", want, applied)
		}
	}
	for _, bad := range []string{".localhost", "REPLACE_ME"} {
		if strings.Contains(applied, bad) {
			t.Errorf("the applied manifests still hold %q", bad)
		}
	}
	// Traefik's TLS for the apps' Ingresses comes from Drizzle's resolver.
	if !strings.Contains(string(calls), "annotate ingress gateway --overwrite traefik.ingress.kubernetes.io/router.entrypoints=websecure traefik.ingress.kubernetes.io/router.tls=true traefik.ingress.kubernetes.io/router.tls.certresolver=le") {
		t.Errorf("Allowance's Ingress is not annotated for TLS:\n%s", calls)
	}
	if !strings.Contains(applied, "traefik.ingress.kubernetes.io/router.tls.certresolver: le") {
		t.Errorf("Shop3's Ingress has no TLS resolver:\n%s", applied)
	}
}

// The real overlay, rendered by kubectl kustomize, goes through the same replacement: Kafka and Temporal keep their bare
// localhost, and every host the overlay names moves to the domain.
func TestApplyScript_RealOverlayKeepsBareLocalhost(t *testing.T) {
	rendered := render(t, "../../deploy/hosted")
	sb := applySandbox(t)
	sb.write(sb.fixtures+"/hosted.yaml", rendered, 0o644)
	if out, calls, err := sb.run(installDir+"/apply.sh", nil); err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	calls, _ := os.ReadFile(sb.log) //nolint:gosec // the test's temp directory
	applied := appliedManifests(string(calls))
	if strings.Contains(applied, ".localhost") {
		t.Error("a .localhost host is left in the overlay")
	}
	for _, want := range []string{"drizzle.example.test", "temporal.drizzle.example.test", "1@localhost:9093"} {
		if !strings.Contains(applied, want) {
			t.Errorf("the replaced overlay lacks %q", want)
		}
	}
}

func TestApplyScript_CreatesSecretsFromFilesNeverFromArguments(t *testing.T) {
	sb := applySandbox(t)
	if out, calls, err := sb.run(installDir+"/apply.sh", nil); err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	calls, _ := os.ReadFile(sb.log) //nolint:gosec // the test's temp directory
	var argv []string
	for _, l := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(l, "CALL ") {
			argv = append(argv, l)
		}
	}
	joined := strings.Join(argv, "\n")
	if strings.Contains(joined, secretSentinel) {
		t.Errorf("a secret value is in a command line:\n%s", joined)
	}
	for _, name := range []string{"drizzle-pg", "drizzle-app", "drizzle-edge-auth", "drizzle-chain"} {
		if !strings.Contains(joined, "create secret generic "+name+" --from-env-file="+sb.dir+"/secrets/") {
			t.Errorf("Secret %s is not created from its env file:\n%s", name, joined)
		}
	}
	if !strings.Contains(joined, "create secret generic mtls-certs --from-file="+sb.dir+"/secrets/certs/ca.pem") {
		t.Errorf("mtls-certs is not created from the certificate files:\n%s", joined)
	}
	// Secrets exist before the overlay that mounts them, and the server dry run comes before the real apply.
	inOrder(t, string(calls), "CALL kubectl create namespace drizzle", "CALL kubectl -n drizzle create secret generic drizzle-app",
		"CALL kubectl -n drizzle create secret generic mtls-certs", "CALL kubectl apply --dry-run=server", "CALL kubectl -n drizzle delete job --all")
	if lastIndex(argv, "CALL kubectl apply -f -") < slices.Index(argv, "CALL kubectl -n drizzle delete job --all --ignore-not-found") {
		t.Errorf("the overlay is not applied after the old Jobs are deleted:\n%s", joined)
	}
}

func TestApplyScript_RefusesWithoutSecrets(t *testing.T) {
	for _, missing := range []string{"secrets/app.env", "secrets/edge.env", "secrets/chain.env", "secrets/certs/ca.pem"} {
		sb := applySandbox(t)
		if err := os.Remove(sb.dir + "/" + missing); err != nil {
			t.Fatal(err)
		}
		out, calls, err := sb.run(installDir+"/apply.sh", nil)
		if err == nil || !strings.Contains(out, filepath.Base(missing)) {
			t.Errorf("without %s: err %v, output %q, want a refusal naming it", missing, err, out)
		}
		if strings.Contains(calls, "CALL kubectl") || strings.Contains(out, secretSentinel) {
			t.Errorf("without %s: called kubectl anyway, or printed a secret:\n%s\n%s", missing, out, calls)
		}
	}
}

func TestApplyScript_RefusesAPlaceholderThatIsLeft(t *testing.T) {
	sb := applySandbox(t)
	sb.write(sb.fixtures+"/shop3.yaml", fixtureShop3+"  SHOP3_NEW_URL: REPLACE_ME\n", 0o644)
	out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=shop3"})
	if err == nil || !strings.Contains(out, "REPLACE_ME") {
		t.Errorf("err %v, output %q, want a refusal naming REPLACE_ME", err, out)
	}
	if strings.Contains(calls, "IN: kind: ConfigMap") && strings.Contains(calls, "name: shop3-config") {
		t.Errorf("a ConfigMap with a placeholder was applied:\n%s", calls)
	}
	out, _, err = sb.run(installDir+"/apply.sh", []string{"APPS=allowance", "HOSTED_DOMAIN="})
	if err == nil || !strings.Contains(out, "HOSTED_DOMAIN") {
		t.Errorf("apps without a domain: err %v, output %q", err, out)
	}
	out, _, err = sb.run(installDir+"/apply.sh", []string{"HOSTED_DOMAIN=bad/domain"})
	if err == nil || !strings.Contains(out, "HOSTED_DOMAIN") {
		t.Errorf("a domain with a slash: err %v, output %q", err, out)
	}
}

func TestApplyScript_Shop3DatabaseAndSecretAreMadeOnce(t *testing.T) {
	sb := applySandbox(t)
	out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=shop3"})
	if err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	for _, want := range []string{"CALL kubectl -n drizzle exec -i deploy/postgres -- psql -U drizzle -d postgres -v ON_ERROR_STOP=1 -q", "IN: select 'create database shop3 owner shop3'", "IN: alter role shop3 with password '"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q:\n%s", want, calls)
		}
	}
	// The role's password and the merchant key travel on stdin and in an env file, never in a command line.
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "CALL ") && (strings.Contains(l, "password '") || strings.Contains(l, secretSentinel)) {
			t.Errorf("a secret is in a command line: %s", l)
		}
	}
	inOrder(t, calls, "CALL kubectl -n drizzle rollout status deployment/postgres", "CALL kubectl -n drizzle exec -i", "CALL kubectl -n drizzle create secret generic shop3-app", "CALL kubectl -n drizzle rollout restart deployment/shop3")

	again := applySandbox(t)
	again.setEnv("STUB_EXISTING=shop3-app")
	_, calls, err = again.run(installDir+"/apply.sh", []string{"APPS=shop3"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(calls, "exec -i") || strings.Contains(calls, "create secret generic shop3-app") {
		t.Errorf("a second run changed the shop's role or Secret:\n%s", calls)
	}
}

func TestApplyScript_AllowanceSecretIsTheFileOrGeneratedOnce(t *testing.T) {
	sb := applySandbox(t)
	sb.write(sb.dir+"/secrets/allowance.env", "ALLOWANCE_JWT_KEY="+secretSentinel+"\n", 0o600)
	_, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=allowance"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls, "CALL kubectl -n allowance create secret generic allowance-secrets --from-env-file="+sb.dir+"/secrets/allowance.env") {
		t.Errorf("allowance.env is not used:\n%s", calls)
	}

	gen := applySandbox(t)
	_, calls, err = gen.run(installDir+"/apply.sh", []string{"APPS=allowance"})
	if err != nil || !strings.Contains(calls, "CALL kubectl -n allowance create secret generic allowance-secrets --from-env-file=") {
		t.Fatalf("no generated Secret: %v\n%s", err, calls)
	}
	kept := applySandbox(t)
	kept.setEnv("STUB_EXISTING=allowance-secrets")
	_, calls, err = kept.run(installDir+"/apply.sh", []string{"APPS=allowance"})
	if err != nil || strings.Contains(calls, "create secret generic allowance-secrets") {
		t.Errorf("an existing Secret was replaced (its master key would orphan every sealed key): %v\n%s", err, calls)
	}
}

// A kubectl error on the existence check is not "the Secret is missing": generating a new master key would orphan every
// sealed wallet key.
func TestApplyScript_APIErrorIsNotAMissingSecret(t *testing.T) {
	for _, app := range []string{"allowance", "shop3"} {
		sb := applySandbox(t)
		sb.setEnv("STUB_API_ERROR=1")
		out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=" + app})
		if err == nil {
			t.Errorf("%s: apply.sh passed although `get secret` failed:\n%s", app, out)
		}
		if strings.Contains(calls, "create secret generic allowance-secrets") || strings.Contains(calls, "create secret generic shop3-app") || strings.Contains(calls, "exec -i") {
			t.Errorf("%s: a Secret or role was generated after an API error:\n%s", app, calls)
		}
	}
}

// A pod that cannot start for a missing Secret key shows as CreateContainerConfigError; a failed pod list is a failure too.
func TestApplyScript_ReadyStepFailsOnConfigErrorsAndListErrors(t *testing.T) {
	sb := applySandbox(t)
	sb.write(sb.stubs+"/kubectl", strings.Replace(stubScript, "case \" $* \" in\n", "case \"$*\" in\n*\"get pods -A\"*) echo \"drizzle  pour-1  0/1  CreateContainerConfigError  0  1m\"; exit 0 ;; esac\ncase \" $* \" in\n", 1), 0o755)
	out, _, err := sb.run(installDir+"/apply.sh", nil)
	if err == nil || !strings.Contains(out, "CreateContainerConfigError") {
		t.Errorf("a CreateContainerConfigError pod passed: %v\n%s", err, out)
	}
	sb = applySandbox(t)
	sb.write(sb.stubs+"/kubectl", strings.Replace(stubScript, "case \" $* \" in\n", "case \"$*\" in\n*\"get pods -A\"*) exit 1 ;; esac\ncase \" $* \" in\n", 1), 0o755)
	if out, _, err = sb.run(installDir+"/apply.sh", nil); err == nil {
		t.Errorf("a failed pod list passed:\n%s", out)
	}
}

// --- deploy.sh ---

func deploySandbox(t *testing.T) (*sandbox, []string) {
	t.Helper()
	sb := newSandbox(t, "ssh", "make")
	secretsFixtures(sb, sb.dir+"/secrets")
	sb.setEnv("CERTS_DIR="+sb.dir+"/secrets/certs", "SSH_OPTS=-i key-path")
	return sb, []string{"--secrets-dir", sb.dir + "/secrets", "--drizzle-ref", "v1", "--allowance-ref", "v2", "--shop3-ref", "v3"}
}

func TestDeployScript_DryRunListsEverySteps(t *testing.T) {
	sb, args := deploySandbox(t)
	// 192.0.2.7 is in the range RFC 5737 reserves for documentation: no real host.
	out, calls, err := sb.run(installDir+"/deploy.sh", nil, append([]string{"--dry-run", "ubuntu@192.0.2.7"}, args...)...)
	if err != nil {
		t.Fatalf("deploy.sh: %v\n%s", err, out)
	}
	want := []string{"secrets", "certs", "prepare", "copy-secrets", "copy-installer", "install"}
	if got := steps(out); !slices.Equal(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
	if !strings.Contains(out, "192.0.2.7.sslip.io") || !strings.Contains(out, "0600") {
		t.Errorf("the dry run does not give the default domain and the file mode:\n%s", out)
	}
	if calls != "" || strings.Contains(out, secretSentinel) {
		t.Errorf("the dry run ran a command or printed a secret:\n%s\n%s", out, calls)
	}
}

func TestDeployScript_CopiesSecretsOnStdinWithMode0600(t *testing.T) {
	sb, args := deploySandbox(t)
	out, calls, err := sb.run(installDir+"/deploy.sh", nil, append([]string{"--domain", "example.test", "ubuntu@vm"}, args...)...)
	if err != nil {
		t.Fatalf("deploy.sh: %v\n%s\n%s", err, out, calls)
	}
	if strings.Contains(out, secretSentinel) || strings.Contains(calls, secretSentinel) {
		t.Errorf("a secret value is in the output or a command line:\n%s\n%s", out, calls)
	}
	for _, f := range []string{"pg.env", "app.env", "edge.env", "chain.env", "certs/ca.pem", "certs/signer-key.pem", "certs/treasury-key.pem"} {
		want := "CALL ssh -i key-path ubuntu@vm sudo sh -c 'umask 077; cat > /opt/drizzle-demo/secrets/" + f + " && chmod 0600 /opt/drizzle-demo/secrets/" + f + "'"
		if !strings.Contains(calls, want) {
			t.Errorf("no 0600 copy of %s; calls:\n%s", f, calls)
		}
	}
	inOrder(t, calls, "CALL make -C ", "CALL ssh -i key-path ubuntu@vm sudo install -d -m 0700", "CALL ssh -i key-path ubuntu@vm sudo sh -c 'umask 077; cat > /opt/drizzle-demo/secrets/pg.env",
		"CALL ssh -i key-path ubuntu@vm sudo sh -c 'umask 077; cat > /opt/drizzle-demo/bootstrap/install-k3s.sh", "CALL ssh -i key-path ubuntu@vm sudo systemd-run --quiet --collect --wait --pipe --unit drizzle-install env DEMO_HOME=/opt/drizzle-demo DOMAIN=example.test DRIZZLE_REF=v1 ALLOWANCE_REF=v2 SHOP3_REF=v3 sh /opt/drizzle-demo/bootstrap/install-k3s.sh")
}

func TestDeployScript_RefusesWhatItCannotUse(t *testing.T) {
	sb, args := deploySandbox(t)
	if err := os.Remove(sb.dir + "/secrets/chain.env"); err != nil {
		t.Fatal(err)
	}
	out, calls, err := sb.run(installDir+"/deploy.sh", nil, append([]string{"--domain", "example.test", "ubuntu@vm"}, args...)...)
	if err == nil || !strings.Contains(out, "chain.env") || strings.Contains(calls, "CALL ssh") {
		t.Errorf("without chain.env: err %v, output %q, calls %q, want a refusal before any ssh", err, out, calls)
	}

	sb, args = deploySandbox(t)
	for name, bad := range map[string][]string{
		"a ref that is a command": {"--drizzle-ref", "v1; reboot"},
		"a ref that is an option": {"--shop3-ref", "-oProxyCommand=x"},
		"a domain with a slash":   {"--domain", "a/b"},
	} {
		out, calls, err := sb.run(installDir+"/deploy.sh", nil, append(append([]string{"ubuntu@vm", "--domain", "example.test"}, args...), bad...)...)
		if err == nil || strings.Contains(calls, "CALL ssh") {
			t.Errorf("%s: err %v, output %q, calls %q", name, err, out, calls)
		}
	}
	if _, _, err := sb.run(installDir+"/deploy.sh", nil, "ubuntu@vm"); err == nil {
		t.Error("deploy.sh ran without the three refs")
	}
	if _, _, err := sb.run(installDir+"/deploy.sh", nil, append([]string{"ubuntu@a-name"}, args...)...); err == nil {
		t.Error("deploy.sh guessed a domain for a host name")
	}
}

// --- the scripts as files ---

func TestInstallScripts_Parse(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	for _, script := range []string{"install-k3s.sh", "apply.sh", "deploy.sh"} {
		if out, err := exec.Command("sh", "-n", installDir+"/"+script).CombinedOutput(); err != nil { //nolint:gosec // the repository's script
			t.Errorf("sh -n %s: %v\n%s", script, err, out)
		}
	}
}

// hosted-check (the k3d check) and the VM install apply the overlay through the same script, so what k3d proves is what
// the VM runs.
func TestHostedCheck_UsesTheSharedApplyScript(t *testing.T) {
	raw, err := os.ReadFile("../../make/hosted.mk")
	if err != nil {
		t.Fatal(err)
	}
	install, err := os.ReadFile(installDir + "/install-k3s.sh") //nolint:gosec // the repository's script
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"make/hosted.mk": string(raw), "install-k3s.sh": string(install)} {
		if !strings.Contains(text, "deploy/hosted/install/apply.sh") {
			t.Errorf("%s does not call deploy/hosted/install/apply.sh", name)
		}
	}
}

// Drizzle's pods are waited for before either app is applied, and each app's restart is followed by a wait on its own
// workloads, so a pod that a restart is replacing is never what a wait selects.
func TestApplyScript_WaitsForDrizzleBeforeTheAppsAndAfterEachRestart(t *testing.T) {
	sb := applySandbox(t)
	if out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=allowance shop3"}); err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	calls, _ := os.ReadFile(sb.log) //nolint:gosec // the test's temp directory
	inOrder(t, string(calls),
		"CALL kubectl apply --dry-run=server",
		"CALL kubectl -n drizzle wait --for=condition=complete job --all",
		"CALL kubectl -n drizzle wait --for=condition=Ready pod",
		"CALL kubectl create namespace allowance",
		"CALL kubectl -n allowance rollout restart deployment/gateway",
		"CALL kubectl -n allowance rollout status statefulset/postgres",
		"CALL kubectl -n allowance rollout status deployment/gateway",
		"CALL kubectl -n drizzle rollout restart deployment/shop3",
		"CALL kubectl -n drizzle rollout status deployment/shop3",
		"CALL kubectl get pods -A")
	if n := strings.Count(string(calls), "wait --for=condition=Ready pod"); n != 1 {
		t.Errorf("%d waits on every pod, want one: a second would run while an app restarts", n)
	}
}

// The Ingress that apply.sh creates for the shop is the row docs/hosting.md lists for it: the host, the service and its
// port, and public, which means no middleware.
func TestApplyScript_ShopIngressIsThePublicSurfaceRow(t *testing.T) {
	_, rows := publicSurface(t)
	var row []string
	for _, r := range rows {
		if r[4] == "Shop3" {
			row = r
		}
	}
	if row == nil {
		t.Fatal("docs/hosting.md has no Shop3 row")
	}
	sb := applySandbox(t)
	if out, calls, err := sb.run(installDir+"/apply.sh", []string{"APPS=shop3"}); err != nil {
		t.Fatalf("apply.sh: %v\n%s\n%s", err, out, calls)
	}
	calls, _ := os.ReadFile(sb.log) //nolint:gosec // the test's temp directory
	applied := appliedManifests(string(calls))
	m := regexp.MustCompile(`(?s)kind: Ingress\nmetadata:\n  name: shop3\n.*?host: (\S+)\n.*?path: (\S+)\n.*?name: (\S+)\n\s+port:\n\s+number: (\d+)`).FindStringSubmatch(applied)
	if m == nil {
		t.Fatalf("no Ingress shop3 in the applied manifests:\n%s", applied)
	}
	if got, want := strings.Replace(m[1], ".example.test", ".localhost", 1), row[0]; got != want {
		t.Errorf("the Ingress routes host %s, the table says %s", got, want)
	}
	if m[2] != row[1] || m[3]+":"+m[4] != row[2] {
		t.Errorf("the Ingress routes %s to %s:%s, the table says %s to %s", m[2], m[3], m[4], row[1], row[2])
	}
	if row[3] == "public" && strings.Contains(applied, "router.middlewares") {
		t.Error("the table says the shop is public, but its Ingress has a middleware")
	}
}
