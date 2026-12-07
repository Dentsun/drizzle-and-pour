// Package obs_test checks the committed Grafana files without a running stack: the dashboards parse, the ten alert
// rules carry the agreed thresholds in base units, and every metric an expression reads is one the code exports. The
// Compose-level checks (Grafana lists them, Prometheus parses them) are in test/stack.
package obs_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

const (
	grafanaDir = "../../deploy/compose/obs/grafana"
	// defaultBufferMinor is DRIZZLE_TREASURY_BUFFER_MINOR's default: the $50.00 the low liquidity alert guards.
	defaultBufferMinor = 5000
	// lowGasWei is 0.005 ETH.
	lowGasWei = 5_000_000_000_000_000
)

type rule struct {
	UID, Title, For, Expr, Op string
	Threshold                 float64
}

// rules reads provisioning/alerting/rules.yml line by line. The file is written in one fixed layout (the module has no
// YAML dependency), and Compose's own check reads the rules back from Grafana's API.
func rules(t *testing.T) []rule {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(grafanaDir, "provisioning/alerting/rules.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []rule
	var armed bool
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(s, "- uid: "):
			out = append(out, rule{UID: strings.TrimPrefix(s, "- uid: ")})
		case len(out) == 0:
		case strings.HasPrefix(s, "title: "):
			out[len(out)-1].Title = unquote(strings.TrimPrefix(s, "title: "))
		case strings.HasPrefix(s, "for: "):
			out[len(out)-1].For = strings.TrimPrefix(s, "for: ")
		case strings.HasPrefix(s, "expr: "):
			out[len(out)-1].Expr = unquote(strings.TrimPrefix(s, "expr: "))
		case s == "type: lt" || s == "type: gt":
			out[len(out)-1].Op, armed = strings.TrimPrefix(s, "type: "), true
		case armed && strings.HasPrefix(s, "- "):
			v, err := strconv.ParseFloat(strings.TrimPrefix(s, "- "), 64)
			if err != nil {
				t.Fatalf("rule %s: threshold %q: %v", out[len(out)-1].UID, s, err)
			}
			out[len(out)-1].Threshold, armed = v, false
		}
	}
	return out
}

func unquote(s string) string {
	return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(s, "'"), "'"), "''", "'")
}

type panel struct {
	Title   string `json:"title"`
	Type    string `json:"type"`
	Targets []struct {
		Expr string `json:"expr"`
	} `json:"targets"`
}

type dashboard struct {
	UID    string  `json:"uid"`
	Title  string  `json:"title"`
	Panels []panel `json:"panels"`
}

func dashboards(t *testing.T) []dashboard {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(grafanaDir, "dashboards/*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out []dashboard
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // G304: a file the glob of the committed dashboards matched
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out = append(out, d)
	}
	return out
}

func TestObsFiles_FourDashboardsWithQueries(t *testing.T) {
	want := map[string]string{
		"drizzle-authorization": "Drizzle Authorization", "drizzle-ledger": "Drizzle Ledger",
		"drizzle-pour": "Drizzle Pour", "drizzle-treasury": "Drizzle Treasury",
	}
	ds := dashboards(t)
	if len(ds) != len(want) {
		t.Fatalf("%d dashboard files, want %d", len(ds), len(want))
	}
	for _, d := range ds {
		if want[d.UID] != d.Title {
			t.Errorf("dashboard uid %q titled %q, want one of %v", d.UID, d.Title, want)
		}
		delete(want, d.UID)
		if len(d.Panels) == 0 {
			t.Errorf("%s has no panels", d.UID)
		}
		for _, p := range d.Panels {
			if len(p.Targets) == 0 {
				t.Errorf("%s panel %q has no query", d.UID, p.Title)
			}
			for _, q := range p.Targets {
				if strings.TrimSpace(q.Expr) == "" || strings.Contains(q.Expr, "$") {
					t.Errorf("%s panel %q: expression %q is empty or uses a Grafana variable", d.UID, p.Title, q.Expr)
				}
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("dashboards missing: %v", want)
	}
}

func TestObsFiles_TenAlertRulesWithAgreedThresholds(t *testing.T) {
	// Thresholds are in each metric's own units: base units for the treasury balances, seconds for ages.
	want := map[string]struct {
		op     string
		limit  float64
		for_   string
		anchor string
	}{
		"drizzle-ledger-invariant":     {"lt", 1, "1m", "ledger_invariant_ok"},
		"drizzle-auth-latency":         {"gt", 0.1, "5m", "drizzle_auth_duration_seconds_bucket"},
		"drizzle-outbox-stuck":         {"gt", 60, "0s", "outbox_lag_seconds"},
		"drizzle-replication-slot-lag": {"gt", 1 << 30, "10m", "replication_slot_lag_bytes"},
		"drizzle-settlement-late":      {"gt", 1800, "0s", "drizzle_settlement_pending_seconds"},
		"drizzle-low-liquidity":        {"lt", float64(usdc.BaseFromCents(defaultBufferMinor)), "1m", `asset="usdc"`},
		"drizzle-low-gas":              {"lt", lowGasWei, "1m", `asset="eth"`},
		"drizzle-recon-exception":      {"gt", 3600, "0s", "drizzle_recon_exception_max_age_seconds"},
		"drizzle-inv8-broken":          {"lt", 1, "1m", `invariant="INV-8"`},
		"drizzle-transfer-unverified":  {"gt", 0, "0s", "drizzle_transfers_unverified_total"},
	}
	got := rules(t)
	if len(got) != len(want) {
		t.Fatalf("%d rules, want %d", len(got), len(want))
	}
	for _, r := range got {
		w, ok := want[r.UID]
		if !ok {
			t.Errorf("unexpected rule %q", r.UID)
			continue
		}
		delete(want, r.UID)
		if r.Op != w.op || r.Threshold != w.limit || r.For != w.for_ || !strings.Contains(r.Expr, w.anchor) || r.Title == "" {
			t.Errorf("rule %s = %+v, want %s %v for %s over %s", r.UID, r, w.op, w.limit, w.for_, w.anchor)
		}
	}
	if len(want) != 0 {
		t.Errorf("rules missing: %v", want)
	}
}

// notExportedYet are series the spec names and the dashboards and alerts read, which no service exports today. The
// rules stay quiet (no data is OK) until one does; delete the entry when its exporter lands.
var notExportedYet = map[string]bool{"outbox_lag_seconds": true, "replication_slot_lag_bytes": true}

// exported is every metric name the services and platform code register, found by scanning for the string literal.
func exported(t *testing.T) map[string]bool {
	t.Helper()
	re := regexp.MustCompile(`"((?:drizzle|ledger|outbox|replication)_[a-z0-9_]+)"`)
	out := map[string]bool{}
	for _, dir := range []string{"../../services", "../../platform"} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			raw, err := os.ReadFile(p) //nolint:gosec // G304: a Go file found by walking the repo's own source
			if err != nil {
				return err
			}
			for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
				out[m[1]] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestObsFiles_EveryMetricIsExported(t *testing.T) {
	names := regexp.MustCompile(`\b(?:drizzle|ledger|outbox|replication)_[a-z0-9_]+`)
	have := exported(t)
	check := func(where, expr string) {
		for _, n := range names.FindAllString(expr, -1) {
			base := n
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if trimmed := strings.TrimSuffix(n, suffix); trimmed != n && have[trimmed] {
					base = trimmed
				}
			}
			if !have[base] && !notExportedYet[base] {
				t.Errorf("%s reads %q, which no service exports", where, n)
			}
		}
	}
	for _, d := range dashboards(t) {
		for _, p := range d.Panels {
			for _, q := range p.Targets {
				check(d.UID+" / "+p.Title, q.Expr)
			}
		}
	}
	for _, r := range rules(t) {
		check(r.UID, r.Expr)
	}
	for n := range notExportedYet {
		if have[n] {
			t.Errorf("%s is exported now: remove it from notExportedYet", n)
		}
	}
}
