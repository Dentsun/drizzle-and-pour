//go:build integration

package stack_test

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"
)

var (
	wantDashboards = []string{"drizzle-authorization", "drizzle-ledger", "drizzle-pour", "drizzle-treasury"}
	wantRules      = []string{
		"drizzle-ledger-invariant", "drizzle-auth-latency", "drizzle-outbox-stuck", "drizzle-replication-slot-lag",
		"drizzle-settlement-late", "drizzle-low-liquidity", "drizzle-low-gas", "drizzle-recon-exception",
		"drizzle-inv8-broken", "drizzle-transfer-unverified",
	}
)

// grafana is the running obs stack: the two base URLs and the admin password. The test skips when Grafana does not
// answer, or fails if CI is set, like TestStack.
type grafana struct {
	ctx          context.Context
	url, promURL string
	user, pass   string
}

func newGrafana(t *testing.T) grafana {
	t.Helper()
	g := grafana{
		ctx:     t.Context(),
		url:     "http://" + addr(t, "DRIZZLE_GRAFANA_PORT", 3000),
		promURL: "http://" + addr(t, "DRIZZLE_PROMETHEUS_PORT", 9090),
		user:    "admin", pass: os.Getenv("DRIZZLE_GRAFANA_ADMIN_PASSWORD"),
	}
	if g.pass == "" {
		g.pass = "admin"
	}
	if getJSON(g.ctx, t, g.url+"/api/health", "", "", nil) != http.StatusOK {
		if os.Getenv("CI") != "" {
			t.Fatal("Grafana is not running: the CI job must start the obs stack first")
		}
		t.Skip("Grafana is not running: run make up STACKS=obs first")
	}
	return g
}

func (g grafana) get(t *testing.T, path string, out any) int {
	t.Helper()
	return getJSON(g.ctx, t, g.url+path, g.user, g.pass, out)
}

type provisionedRule struct {
	UID   string `json:"uid"`
	Title string `json:"title"`
	Data  []struct {
		DatasourceUID string `json:"datasourceUid"`
		Model         struct {
			Expr string `json:"expr"`
		} `json:"model"`
	} `json:"data"`
}

// rules is the provisioned rules, or nil while Grafana does not answer yet.
func (g grafana) rules(t *testing.T) []provisionedRule {
	t.Helper()
	var rs []provisionedRule
	if g.get(t, "/api/v1/provisioning/alert-rules", &rs) != http.StatusOK {
		return nil
	}
	return rs
}

func TestGrafana_DashboardsAndAlertsProvisioned(t *testing.T) {
	g := newGrafana(t)

	eventually(t, "four dashboards", 60*time.Second, func() bool {
		var found []struct {
			UID string `json:"uid"`
		}
		g.get(t, "/api/search?type=dash-db&tag=drizzle", &found)
		var uids []string
		for _, f := range found {
			uids = append(uids, f.UID)
		}
		slices.Sort(uids)
		return slices.Equal(uids, wantDashboards)
	})

	var uids []string
	eventually(t, "ten alert rules", 60*time.Second, func() bool {
		uids = uids[:0]
		var rs []provisionedRule
		if g.get(t, "/api/v1/provisioning/alert-rules", &rs) != http.StatusOK {
			return false
		}
		for _, r := range rs {
			uids = append(uids, r.UID)
		}
		slices.Sort(uids)
		return slices.Equal(uids, slices.Sorted(slices.Values(wantRules)))
	})

	// The first evaluation is within the group interval (1m). A rule whose query or expression does not run reports
	// health "error", and so does one that ran before Prometheus was ready, until its next evaluation a minute later:
	// an error is "not yet", and a rule still in error at the deadline fails the test (the log names it). "nodata" is
	// fine for a series nothing exports yet.
	eventually(t, "every rule evaluated without error", 3*time.Minute, func() bool {
		var res struct {
			Data struct {
				Groups []struct {
					Rules []struct {
						Name   string `json:"name"`
						Health string `json:"health"`
					} `json:"rules"`
				} `json:"groups"`
			} `json:"data"`
		}
		if g.get(t, "/api/prometheus/grafana/api/v1/rules", &res) != http.StatusOK {
			return false
		}
		evaluated := 0
		for _, grp := range res.Data.Groups {
			for _, r := range grp.Rules {
				if r.Health == "error" {
					t.Logf("rule %q reports health error; waiting for its next evaluation", r.Name)
				}
				if r.Health == "ok" || r.Health == "nodata" {
					evaluated++
				}
			}
		}
		return evaluated == len(wantRules)
	})
}

// TestGrafana_PromQLValid sends every dashboard and alert expression to the pinned Prometheus, whose own parser is the
// authority: a parse error is HTTP 400, a valid expression that matches nothing is 200 with an empty result.
func TestGrafana_PromQLValid(t *testing.T) {
	g := newGrafana(t)
	exprs := map[string]string{}
	for _, uid := range wantDashboards {
		var d struct {
			Dashboard struct {
				Panels []struct {
					Title   string `json:"title"`
					Targets []struct {
						Expr string `json:"expr"`
					} `json:"targets"`
				} `json:"panels"`
			} `json:"dashboard"`
		}
		eventually(t, "dashboard "+uid, 60*time.Second, func() bool { return g.get(t, "/api/dashboards/uid/"+uid, &d) == http.StatusOK })
		for _, p := range d.Dashboard.Panels {
			for i, q := range p.Targets {
				exprs[uid+" / "+p.Title+" / "+string(rune('A'+i))] = q.Expr
			}
		}
	}
	eventually(t, "alert rules", 60*time.Second, func() bool { return len(g.rules(t)) == len(wantRules) })
	for _, r := range g.rules(t) {
		for _, d := range r.Data {
			if d.DatasourceUID == "prometheus" {
				exprs["rule "+r.UID] = d.Model.Expr
			}
		}
	}
	if len(exprs) < len(wantDashboards)+len(wantRules) {
		t.Fatalf("only %d expressions found", len(exprs))
	}
	for where, expr := range exprs {
		var out struct{ Status string }
		eventually(t, "Prometheus answering for "+where, 60*time.Second, func() bool {
			return getJSON(g.ctx, t, g.promURL+"/api/v1/query?query="+url.QueryEscape(expr), "", "", nil) != 0
		})
		if s := getJSON(g.ctx, t, g.promURL+"/api/v1/query?query="+url.QueryEscape(expr), "", "", &out); s != http.StatusOK || out.Status != "success" {
			t.Errorf("%s: Prometheus rejected %q (HTTP %d)", where, expr, s)
		}
	}
}
