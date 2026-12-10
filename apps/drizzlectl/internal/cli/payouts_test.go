package cli

import (
	"strings"
	"testing"
)

func TestPayouts_ListsTheShopsPayoutsWithItsKey(t *testing.T) {
	e := newEnv(t)
	e.on("GET /v1/acquirer/payouts", scriptedReply{200, map[string]any{"payouts": []map[string]any{
		{"business_date": "2026-12-04", "status": "confirmed", "currency": "USD", "captures_minor": 10000, "refunds_minor": 0,
			"interchange_minor": 180, "fee_minor": 50, "payout_minor": 9770, "payout_address": "0x90F79bf6EB2c4f870365E785982E1f101E93b906",
			"tx_hash": "0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060", "capture_lifecycle_ids": []string{"202612040000042"}, "refund_lifecycle_ids": []string{}},
		{"business_date": "2026-12-05", "status": "nothing_due", "currency": "USD", "captures_minor": 0, "refunds_minor": 3500,
			"interchange_minor": -53, "fee_minor": 0, "payout_minor": -3447, "payout_address": "", "tx_hash": "",
			"capture_lifecycle_ids": []string{}, "refund_lifecycle_ids": []string{"202612040000042"}},
	}}})
	if code := e.run("payouts", "--from", "2026-12-01", "--to", "2026-12-05"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	calls := e.calls("GET", "/v1/acquirer/payouts")
	if len(calls) != 1 || calls[0].bearer != e.merchantKey || calls[0].query != "from=2026-12-01&to=2026-12-05" {
		t.Fatalf("calls %+v, want one with the shop's key and the range", calls)
	}
	want := "business_date 2026-12-04 status confirmed captures_minor 10000 refunds_minor 0 interchange_minor 180 fee_minor 50 payout_minor 9770 tx_hash 0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060\n" +
		"business_date 2026-12-05 status nothing_due captures_minor 0 refunds_minor 3500 interchange_minor -53 fee_minor 0 payout_minor -3447 tx_hash -\n"
	if got := e.out.String(); got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestPayouts_DefaultRangeIsTheLastSevenDays(t *testing.T) {
	e := newEnv(t)
	e.on("GET /v1/acquirer/payouts", scriptedReply{200, map[string]any{"payouts": []any{}}})
	if code := e.run("payouts"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if calls := e.calls("GET", "/v1/acquirer/payouts"); len(calls) != 1 || calls[0].query != "from=2026-11-29&to=2026-12-05" {
		t.Fatalf("calls %+v, want the seven days to today", calls)
	}
	e.run("payouts", "--to", "2026-12-10")
	if calls := e.calls("GET", "/v1/acquirer/payouts"); len(calls) != 2 || calls[1].query != "from=2026-12-04&to=2026-12-10" {
		t.Fatalf("calls %+v, want the seven days to --to", calls)
	}
}

func TestPayouts_RefusesWithoutTheShopKeyBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	e.vars["DRIZZLE_NETWORK_SIM_MERCHANT_KEYS"] = "SIMCOFFEE000001=" + e.merchantKey
	if code := e.run("payouts"); code != 1 || !strings.Contains(e.err.String(), "DRIZZLE_NETWORK_SIM_MERCHANT_KEYS") || strings.Contains(e.err.String(), e.merchantKey) {
		t.Fatalf("exit %d: %s; want 1 naming the variable and not the key", code, e.err.String())
	}
	if n := len(e.calls("GET", "/v1/acquirer/payouts")); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
}

func TestPayouts_BadDateRefusedBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{
		{"payouts", "--from", "2026-12-1"}, {"payouts", "--to", "yesterday"}, {"payouts", "--from", "2026-12-06", "--to", "2026-12-05"}, {"payouts", "extra"},
	} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if n := len(e.calls("GET", "/v1/acquirer/payouts")); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
}
