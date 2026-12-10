package ops_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
)

func TestNetworkSim_PayoutsOf_AsksForTheLifecycleAndParsesTheReply(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"payouts":[{"merchant_id":"SHOP30000000001","business_date":"2026-12-05","status":"confirmed",` +
			`"currency":"USD","payout_minor":9770,"payout_address":"0x90F79bf6EB2c4f870365E785982E1f101E93b906",` +
			`"tx_hash":"0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060","updated_at":"2026-12-06T02:01:00Z"}]}`))
	}))
	defer srv.Close()
	n, err := ops.NewNetworkSim(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	got, err := n.PayoutsOf(context.Background(), "202612050000042")
	if err != nil {
		t.Fatal(err)
	}
	if asked != "GET /v1/payouts?lifecycle_id=202612050000042" {
		t.Errorf("asked %q", asked)
	}
	if len(got) != 1 || got[0].MerchantID != "SHOP30000000001" || got[0].PayoutMinor != 9770 || got[0].Status != "confirmed" || got[0].UpdatedAt.IsZero() {
		t.Errorf("payouts %+v", got)
	}
}

func TestNetworkSim_PayoutsOf_AnErrorStatusOrBadBodyIsAnError(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"503":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"not json": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
	} {
		srv := httptest.NewServer(h)
		n, err := ops.NewNetworkSim(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.PayoutsOf(context.Background(), "202612050000042"); err == nil {
			t.Errorf("%s: no error", name)
		}
		srv.Close()
	}
}

func TestNewNetworkSim_RefusesAnythingButAnHTTPURL(t *testing.T) {
	for _, u := range []string{"", "network-sim:8091", "ftp://x", "http://"} {
		if _, err := ops.NewNetworkSim(u); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}
