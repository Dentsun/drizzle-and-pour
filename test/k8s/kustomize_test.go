// Package k8s_test checks the Kustomize manifests without a cluster: each overlay renders with `kubectl kustomize`, holds
// every workload with requests, limits and no injected service links, and no secret value sits in a manifest. The
// cluster check is `make k8s-check` on k3d.
package k8s_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const k8sDir = "../../deploy/k8s"

// The workloads both overlays run; the local one adds Anvil.
var baseWorkloads = []string{
	"ledger", "policy", "card-auth", "accounts-api", "pour", "treasury", "signer", "recon", "network-sim", "bank-sim",
	"dashboard", "postgres", "kafka", "connect", "temporal", "temporal-ui", "otel-collector", "prometheus", "tempo",
	"grafana",
}

type doc struct {
	kind, name string
	lines      []string
}

// docs splits a multi-document YAML text and reads each one's top-level kind and metadata name. The manifests are kept
// in plain block style, and the module has no YAML dependency.
func docs(text string) []doc {
	var out []doc
	for _, part := range regexp.MustCompile(`(?m)^---\s*$`).Split(text, -1) {
		d := doc{lines: strings.Split(strings.ReplaceAll(part, "\r\n", "\n"), "\n")}
		inMeta := false
		for _, l := range d.lines {
			switch {
			case strings.HasPrefix(l, "kind: "):
				d.kind = strings.TrimSpace(strings.TrimPrefix(l, "kind: "))
			case l == "metadata:":
				inMeta = true
			case inMeta && strings.HasPrefix(l, "  name: "):
				d.name, inMeta = strings.TrimSpace(strings.TrimPrefix(l, "  name: ")), false
			case inMeta && !strings.HasPrefix(l, " "):
				inMeta = false
			}
		}
		if d.kind != "" {
			out = append(out, d)
		}
	}
	return out
}

var (
	secretEnvName = regexp.MustCompile(`(PASSWORD|PWD|SECRET|_KEY|_KEYS|_PIN|TOKEN|_AUTH)$`)
	envName       = regexp.MustCompile(`^-?\s*name:\s*"?([A-Z][A-Z0-9_]*)"?$`)
)

// secretValues lists every secret value written into a manifest: a Secret with data, a PEM block, or an env entry
// whose name says secret and whose value is a literal. An absolute path is a file reference (a mounted Secret), not a
// value.
func secretValues(name, text string) []string {
	var found []string
	for _, d := range docs(text) {
		for i, l := range d.lines {
			t := strings.TrimSpace(l)
			if d.kind == "Secret" && (strings.HasPrefix(l, "data:") || strings.HasPrefix(l, "stringData:")) {
				found = append(found, name+": Secret "+d.name+" carries "+t)
			}
			if strings.Contains(t, "-----BEGIN ") {
				found = append(found, name+": PEM block in "+d.kind+" "+d.name)
			}
			m := envName.FindStringSubmatch(t)
			if m == nil || !secretEnvName.MatchString(m[1]) || i+1 >= len(d.lines) {
				continue
			}
			next := strings.TrimSpace(d.lines[i+1])
			if v, ok := strings.CutPrefix(next, "value:"); ok {
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				if v != "" && !strings.HasPrefix(v, "/") {
					found = append(found, name+": "+m[1]+" has a literal value in "+d.kind+" "+d.name)
				}
			}
		}
	}
	return found
}

func render(t *testing.T, dir string) string {
	t.Helper()
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl is not on PATH")
	}
	out, err := exec.Command(kubectl, "kustomize", dir).CombinedOutput() //nolint:gosec // fixed directories in the repository
	if err != nil {
		t.Fatalf("kubectl kustomize %s: %v\n%s", dir, err, out)
	}
	return string(out)
}

// configMapRefs lists the ConfigMap names a pod template mounts or reads, so a renamed (hashed) generator that a
// workload no longer finds fails here, not at pod start.
func configMapRefs(d doc) []string {
	var refs []string
	for i, l := range d.lines {
		t := strings.TrimPrefix(strings.TrimSpace(l), "- ")
		if t != "configMap:" && t != "configMapRef:" && t != "configMapKeyRef:" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " -"))
		for _, n := range d.lines[i+1:] {
			if len(n)-len(strings.TrimLeft(n, " ")) <= indent {
				break
			}
			if v, ok := strings.CutPrefix(strings.TrimSpace(n), "name: "); ok {
				refs = append(refs, v)
				break
			}
		}
	}
	return refs
}

func count(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(l), "- "), prefix) {
			n++
		}
	}
	return n
}

func TestKustomize_LocalOverlayBuilds(t *testing.T) {
	for _, o := range []struct {
		name, dir string
		anvil     bool
	}{
		{"local", filepath.Join(k8sDir, "overlays", "local"), true},
		{"hosted", filepath.Join(k8sDir, "overlays", "hosted"), false},
		{"hosted-vm", hostedDir, false},
		{"hosted-k3d", filepath.Join(hostedDir, "k3d"), true},
	} {
		t.Run(o.name, func(t *testing.T) {
			text := render(t, o.dir)
			rendered := docs(text)
			if leaks := secretValues(o.name, text); len(leaks) > 0 {
				t.Errorf("secret values in the rendered overlay:\n%s", strings.Join(leaks, "\n"))
			}

			want := slices.Clone(baseWorkloads)
			if o.anvil {
				want = append(want, "anvil")
			}
			deployments := map[string]bool{}
			configMaps := map[string]bool{}
			for _, d := range rendered {
				switch d.kind {
				case "Deployment":
					deployments[d.name] = true
				case "ConfigMap":
					configMaps[d.name] = true
				}
			}
			for _, w := range want {
				if !deployments[w] {
					t.Errorf("no Deployment %q", w)
				}
			}
			if !o.anvil && deployments["anvil"] {
				t.Error("the hosted overlay runs Anvil")
			}

			refs := 0
			defer func() {
				if refs == 0 {
					t.Error("no workload reads a ConfigMap: the reference check found nothing to check")
				}
			}()
			for _, d := range rendered {
				if d.kind != "Deployment" && d.kind != "Job" && d.kind != "CronJob" {
					continue
				}
				// Kubernetes injects <SERVICE>_PORT variables otherwise, and the Kafka, Connect and Temporal images read
				// variables with those prefixes as their own settings.
				if count(d.lines, "enableServiceLinks: false") != 1 {
					t.Errorf("%s %s: enableServiceLinks is not false", d.kind, d.name)
				}
				containers := count(d.lines, "image: ")
				if r, l := count(d.lines, "requests:"), count(d.lines, "limits:"); r != containers || l != containers {
					t.Errorf("%s %s: %d containers, %d with requests, %d with limits", d.kind, d.name, containers, r, l)
				}
				if p := count(d.lines, "imagePullPolicy: "); p != containers {
					t.Errorf("%s %s: %d containers, %d with an imagePullPolicy", d.kind, d.name, containers, p)
				}
				for _, ref := range configMapRefs(d) {
					refs++
					// Kubernetes publishes kube-root-ca.crt in every namespace (the API server's CA for a projected token).
					if !configMaps[ref] && ref != "kube-root-ca.crt" {
						t.Errorf("%s %s reads ConfigMap %q, which the overlay does not render", d.kind, d.name, ref)
					}
				}
			}
		})
	}
}

func TestKustomize_NoSecretValuesInManifests(t *testing.T) {
	var files int
	walk := func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if e.Name() == ".secrets" {
				return filepath.SkipDir
			}
			return nil
		}
		// Only the manifests: the generated env files beside them hold the local values on purpose and are ignored by Git.
		if ext := filepath.Ext(path); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		raw, err := os.ReadFile(path) //nolint:gosec // a path under the repository's deploy/k8s or deploy/hosted
		if err != nil {
			return err
		}
		files++
		for _, leak := range secretValues(path, string(raw)) {
			t.Error(leak)
		}
		return nil
	}
	for _, dir := range []string{k8sDir, hostedDir} {
		before := files
		if err := filepath.WalkDir(dir, walk); err != nil {
			t.Fatal(err)
		}
		if files == before {
			t.Fatalf("no manifests under %s", dir)
		}
	}
}

func TestSecretValues_FlagsLiteralsOnly(t *testing.T) {
	manifest := `apiVersion: v1
kind: Secret
metadata:
  name: leaked
stringData:
  pin: "1234"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ledger
spec:
  template:
    spec:
      containers:
      - env:
        - name: DRIZZLE_LEDGER_PG_PASSWORD
          value: ledger_app
        - name: DRIZZLE_TREASURY_TLS_KEY
          value: /certs/treasury-key.pem
        - name: DRIZZLE_PAN_HMAC_KEY
          valueFrom:
            secretKeyRef:
              key: DRIZZLE_PAN_HMAC_KEY
              name: drizzle-app
        - name: DRIZZLE_LEDGER_ADDR
          value: 0.0.0.0:9101
`
	got := secretValues("fixture", manifest)
	if len(got) != 2 || !strings.Contains(got[0], "Secret leaked") || !strings.Contains(got[1], "DRIZZLE_LEDGER_PG_PASSWORD") {
		t.Fatalf("secretValues = %q, want the Secret's data and the literal password only", got)
	}
}
