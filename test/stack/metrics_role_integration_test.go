//go:build integration

package stack_test

import (
	"cmp"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// TestGrafana_SlotAlertsReadRecon needs the postgres, kafka, obs and services stacks on a data volume the init scripts
// made: drizzle_metrics has pg_monitor and no table grant in the ledger's database, recon's slot gauges reach
// Prometheus, and the two outbox alerts evaluate on that data. It skips while recon is not running (make up leaves the
// services stack out).
func TestGrafana_SlotAlertsReadRecon(t *testing.T) {
	g := newGrafana(t)
	conn, err := net.DialTimeout("tcp", addr(t, "DRIZZLE_RECON_PORT", 9151), 2*time.Second)
	if err != nil {
		t.Skipf("recon not running (%v): run make up with the services stack first", err)
	}
	_ = conn.Close()

	port, err := strconv.Atoi(cmp.Or(os.Getenv("DRIZZLE_PG_PORT"), "5432"))
	if err != nil {
		t.Fatal(err)
	}
	owner, err := pg.NewPool(g.ctx, pg.Config{Host: "localhost", Port: port, Database: "ledger",
		User: cmp.Or(os.Getenv("DRIZZLE_PG_USER"), "drizzle"), Password: cmp.Or(os.Getenv("DRIZZLE_PG_PASSWORD"), "drizzle")})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	var memberOf []string
	var tableGrants int
	if err := owner.QueryRow(g.ctx, `select
		array(select b.rolname::text from pg_auth_members m join pg_roles b on b.oid = m.roleid where m.member = 'drizzle_metrics'::regrole),
		(select count(*) from pg_class c, aclexplode(c.relacl) a where a.grantee = 'drizzle_metrics'::regrole)`).Scan(&memberOf, &tableGrants); err != nil {
		t.Fatalf("drizzle_metrics on the ledger's database (a volume older than init/12-metrics-role.sh has no such role: make down first): %v", err)
	}
	if !slices.Equal(memberOf, []string{"pg_monitor"}) || tableGrants != 0 {
		t.Fatalf("drizzle_metrics is a member of %v with %d table grants, want pg_monitor only and none", memberOf, tableGrants)
	}

	for _, q := range []string{`drizzle_replication_slot_lag_bytes{slot="debezium_ledger"}`, `drizzle_replication_slot_active{slot="debezium_ledger"} == 1`} {
		eventually(t, q+" in Prometheus", 2*time.Minute, func() bool {
			var r struct{ Data struct{ Result []any } }
			getJSON(g.ctx, t, g.promURL+"/api/v1/query?query="+url.QueryEscape(q), "", "", &r)
			return len(r.Data.Result) == 1
		})
	}

	// "ok" rather than "nodata" shows the rule read a series. Outbox stuck must also be inactive: every slot has its
	// reader. Slot lag may fire after a long load run (no Debezium heartbeat, so a quiet slot keeps other databases' WAL).
	want := []string{"Outbox stuck", "Replication slot lag"}
	eventually(t, "the outbox alerts evaluate on data", 3*time.Minute, func() bool {
		var res struct {
			Data struct {
				Groups []struct {
					Rules []struct {
						Name, Health, State string
					} `json:"rules"`
				} `json:"groups"`
			} `json:"data"`
		}
		if g.get(t, "/api/prometheus/grafana/api/v1/rules", &res) != http.StatusOK {
			return false
		}
		healthy := 0
		for _, grp := range res.Data.Groups {
			for _, r := range grp.Rules {
				if slices.Contains(want, r.Name) {
					if r.Health == "ok" && (r.State == "inactive" || r.Name == "Replication slot lag") {
						healthy++
					} else {
						t.Logf("rule %q: health %s, state %s; waiting", r.Name, r.Health, r.State)
					}
				}
			}
		}
		return healthy == len(want)
	})
}
