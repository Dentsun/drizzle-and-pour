package web_test

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/web"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
)

const (
	payoutHash = "0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060"
	explorer   = "https://explorer.test"
	nextDay    = "2026-12-06"
)

// fakeNetwork answers network-sim's payouts of a lifecycle and records each ask.
type fakeNetwork struct {
	payouts map[string][]ops.Payout
	err     error
	asked   []string
}

func (n *fakeNetwork) PayoutsOf(_ context.Context, lifecycleID string) ([]ops.Payout, error) {
	n.asked = append(n.asked, lifecycleID)
	return n.payouts[lifecycleID], n.err
}

// hopChip reads one hop's slug and done flag from the page, in page order.
var hopChip = regexp.MustCompile(`<li class="hop" data-done="(true|false)" data-hop="([a-z-]+)">`)

func hopsOf(body string) []string {
	var out []string
	for _, m := range hopChip.FindAllStringSubmatch(body, -1) {
		out = append(out, m[2]+"="+m[1])
	}
	return out
}

// settledPayment is a payment that went all the way: captured, cleared and settled on opsDay, paid out, reconciled.
func settledPayment(t *testing.T) (*opsRig, *fakeNetwork) {
	t.Helper()
	g := newOpsRig(t, "", explorer)
	return g, fillSettled(g)
}

func fillSettled(g *opsRig) *fakeNetwork {
	n := g.network
	g.ledger.holds = []*ledgerv1.Hold{{Id: "h1", AccountId: "acct-1", LifecycleId: "lc-paid", AuthorizedMinor: 42_00, CapturedMinor: 42_00,
		Status:    ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED,
		CreatedAt: timestamppb.New(testNow.Add(-26 * time.Hour)), UpdatedAt: timestamppb.New(testNow.Add(-25 * time.Hour))}}
	g.pour.records = []*pourv1.ClearingRecord{{FileId: "f", Seq: 1, LifecycleId: "lc-paid", Kind: "purchase", AmountMinor: 42_00, Status: "posted", BusinessDate: opsDay}}
	g.pour.set(&pourv1.Batch{BusinessDate: opsDay, Status: "settled", NetMinor: 123_456, TxHash: goodTxHash, UpdatedAt: timestamppb.New(testNow.Add(-20 * time.Hour))})
	g.recon.runs[opsDay] = &reconv1.ReconRun{BusinessDate: opsDay, RunNo: 1}
	n.payouts["lc-paid"] = []ops.Payout{{MerchantID: "SHOP30000000001", BusinessDate: opsDay, Status: "confirmed", Currency: "USD", PayoutMinor: 39_00,
		PayoutAddress: "0x90F79bf6EB2c4f870365E785982E1f101E93b906", TxHash: payoutHash, UpdatedAt: testNow.Add(-19 * time.Hour)}}
	return n
}

func TestPayment_FullySettled_NamesEveryHopWithItsAmountAndHashes(t *testing.T) {
	g, _ := settledPayment(t)
	rec := g.do("GET", "/ops/timeline/lc-paid", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	want := "authorized=true captured=true cleared=true settled=true paid-out=true reconciled=true"
	if got := strings.Join(hopsOf(body), " "); got != want {
		t.Fatalf("hops %q, want %q", got, want)
	}
	mustContain(t, body, "lc-paid", "acct-1", "Authorized", "Captured", "Cleared", "Settled to the network", "Paid out to the merchant", "Reconciled",
		"$42.00", "$1,234.56", "$39.00",
		`href="`+explorer+`/tx/`+goodTxHash+`"`, `href="`+explorer+`/tx/`+payoutHash+`"`, "0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	before(t, body, "Authorized", "Captured")
	before(t, body, "Captured", "Cleared")
	before(t, body, "Cleared", "Settled to the network")
	before(t, body, "Settled to the network", "Paid out to the merchant")
	before(t, body, "Paid out to the merchant", "Reconciled")
	if strings.Contains(body, "Pending") {
		t.Errorf("a fully settled payment shows a pending hop:\n%s", body)
	}
}

func TestPayment_SaysTheDayFiguresAreNotThisPaymentsShare(t *testing.T) {
	g, _ := settledPayment(t)
	mustContain(t, g.do("GET", "/ops/timeline/lc-paid", nil).Body.String(), "whole day", "every payment that merchant had cleared")
}

func TestPayment_NotCleared_ShowsTheLaterHopsAsPendingAndAsksNetworkNothing(t *testing.T) {
	g := newOpsRig(t, "", explorer)
	n := g.network
	g.ledger.holds = []*ledgerv1.Hold{{Id: "h1", AccountId: "acct-1", LifecycleId: "lc-new", AuthorizedMinor: 42_00,
		Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, CreatedAt: timestamppb.New(testNow.Add(-time.Minute)), UpdatedAt: timestamppb.New(testNow.Add(-time.Minute))}}
	g.pour.records = []*pourv1.ClearingRecord{{FileId: "f", Seq: 1, LifecycleId: "lc-new", Kind: "purchase", Status: "unknown_card", BusinessDate: opsDay}}
	body := g.do("GET", "/ops/timeline/lc-new", nil).Body.String()
	want := "authorized=true captured=false cleared=false settled=false paid-out=false reconciled=false"
	if got := strings.Join(hopsOf(body), " "); got != want {
		t.Fatalf("hops %q, want %q", got, want)
	}
	mustContain(t, body, "Pending", "$42.00")
	if strings.Contains(body, "/tx/") {
		t.Errorf("a payment that never cleared links a transaction:\n%s", body)
	}
	if len(n.asked) != 0 {
		t.Errorf("network-sim was asked %v for a payment that never cleared", n.asked)
	}
}

func TestPayment_Reversed_SaysSo(t *testing.T) {
	g := newOpsRig(t, "", "")

	g.ledger.holds = []*ledgerv1.Hold{{Id: "h1", LifecycleId: "lc-rev", AuthorizedMinor: 10_00, Status: ledgerv1.HoldStatus_HOLD_STATUS_REVERSED,
		CreatedAt: timestamppb.New(testNow.Add(-time.Hour)), UpdatedAt: timestamppb.New(testNow.Add(-time.Hour))}}
	mustContain(t, g.do("GET", "/ops/timeline/lc-rev", nil).Body.String(), "Reversed")
}

func TestPayment_Refunded_ShowsTheRefundDayWithItsOwnSettlementAndPayout(t *testing.T) {
	g, n := settledPayment(t)
	g.pour.records = append(g.pour.records, &pourv1.ClearingRecord{FileId: "g", Seq: 4, LifecycleId: "lc-paid", Kind: "refund", AmountMinor: 12_00, Status: "posted", BusinessDate: nextDay})
	g.pour.set(&pourv1.Batch{BusinessDate: nextDay, Status: "computed", NetMinor: -50, UpdatedAt: timestamppb.New(testNow)})

	body := g.do("GET", "/ops/timeline/lc-paid", nil).Body.String()
	want := "authorized=true captured=true cleared=true settled=true paid-out=true reconciled=true refunded=true settled=false paid-out=false reconciled=false"
	if got := strings.Join(hopsOf(body), " "); got != want {
		t.Fatalf("hops %q, want %q", got, want)
	}
	mustContain(t, body, "Refunded", "$12.00", nextDay)
	if len(n.asked) != 1 {
		t.Errorf("network-sim asked %v, want one ask for the payment", n.asked)
	}
}

func TestPayment_PayoutStates_OnlyConfirmedIsDone(t *testing.T) {
	for status, note := range map[string]string{
		"pending": "being signed", "sent": "waiting for confirmation", "reverted": "reverted",
		"no_address": "no payout address", "nothing_due": "nothing was due",
	} {
		g, n := settledPayment(t)
		n.payouts["lc-paid"][0].Status = status
		body := g.do("GET", "/ops/timeline/lc-paid", nil).Body.String()
		if got := hopsOf(body); !strings.Contains(strings.Join(got, " "), "paid-out=false") {
			t.Errorf("%s: hops %v, want the payout not done", status, got)
		}
		mustContain(t, body, note)
	}
}

func TestPayment_NetworkDown_OnlyThePayoutHopIsUnknown(t *testing.T) {
	g, n := settledPayment(t)
	n.err = errors.New("connection refused")
	rec := g.do("GET", "/ops/timeline/lc-paid", nil)
	body := rec.Body.String()
	want := "authorized=true captured=true cleared=true settled=true paid-out=false reconciled=true"
	if got := strings.Join(hopsOf(body), " "); rec.Code != http.StatusOK || got != want {
		t.Fatalf("%d, hops %q, want 200 and %q", rec.Code, got, want)
	}
	mustContain(t, body, "network-sim did not answer")
}

func TestPayment_NoNetworkConfigured_PayoutHopSaysSo(t *testing.T) {
	g, _ := settledPayment(t)
	h, err := web.New(web.Deps{AccountsURL: "http://127.0.0.1:8090", BankSimURL: "http://127.0.0.1:9161", Now: func() time.Time { return g.now },
		Ops: &ops.Clients{Ledger: g.ledger, Pour: g.pour, Recon: g.recon}, ExplorerURL: explorer})
	if err != nil {
		t.Fatal(err)
	}
	g.web = h
	rec := g.do("GET", "/ops/timeline/lc-paid", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	mustContain(t, rec.Body.String(), "not connected to network-sim")
}

func TestPayment_HashesLinkOnlyWhenTheyAreHashes(t *testing.T) {
	g, n := settledPayment(t)
	n.payouts["lc-paid"][0].TxHash = `javascript:alert(1)"`
	body := g.do("GET", "/ops/timeline/lc-paid", nil).Body.String()
	if strings.Contains(body, "javascript:alert(1)\"") || strings.Contains(body, `href="javascript`) {
		t.Errorf("a payout hash that is not 32 bytes of hex reached an attribute:\n%s", body)
	}
	mustContain(t, body, `href="`+explorer+`/tx/`+goodTxHash+`"`)
}

func TestPayment_NoExplorer_HashesAreText(t *testing.T) {
	g := newOpsRig(t, "", "")
	n := g.network
	g.ledger.holds = []*ledgerv1.Hold{{Id: "h1", LifecycleId: "lc-paid", AuthorizedMinor: 100, CapturedMinor: 100, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED,
		CreatedAt: timestamppb.New(testNow), UpdatedAt: timestamppb.New(testNow)}}
	g.pour.records = []*pourv1.ClearingRecord{{LifecycleId: "lc-paid", Kind: "purchase", Status: "posted", BusinessDate: opsDay}}
	g.pour.set(&pourv1.Batch{BusinessDate: opsDay, Status: "settled", TxHash: goodTxHash, UpdatedAt: timestamppb.New(testNow)})
	n.payouts["lc-paid"] = []ops.Payout{{BusinessDate: opsDay, Status: "confirmed", Currency: "USD", PayoutMinor: 99, TxHash: payoutHash, UpdatedAt: testNow}}
	body := g.do("GET", "/ops/timeline/lc-paid", nil).Body.String()
	mustContain(t, body, goodTxHash, payoutHash)
	if strings.Contains(body, "/tx/") {
		t.Errorf("a link to an explorer that is not configured:\n%s", body)
	}
}

func TestPayment_UnknownLifecycleIs404(t *testing.T) {
	g := newOpsRig(t, "", "")

	rec := g.do("GET", "/ops/timeline/lc-nope", nil)
	if rec.Code != http.StatusNotFound || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("%d %q, want 404 HTML", rec.Code, rec.Header().Get("Content-Type"))
	}
	mustContain(t, rec.Body.String(), "No card payment with that ID", `href="/ops/timeline"`)
}

func TestPayment_MalformedLifecycleIs404WithoutCallingAnyService(t *testing.T) {
	g := newOpsRig(t, "", "")
	n := g.network
	for _, id := range []string{"a%2Fb", "x%20y", "%3Cscript%3E", strings.Repeat("9", 65), "a.b", "a%00"} {
		if rec := g.do("GET", "/ops/timeline/"+id, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%q: %d, want 404", id, rec.Code)
		}
	}
	if len(g.ledger.asked) != 0 || len(g.pour.recordAsks) != 0 || len(n.asked) != 0 {
		t.Errorf("a malformed ID reached a service: ledger %v, pour %v, network %v", g.ledger.asked, g.pour.recordAsks, n.asked)
	}
}

func TestPayment_NeedsTheOpsLogin(t *testing.T) {
	g := newOpsRig(t, opsAuth, explorer)
	fillSettled(g)
	anonymous := *g
	anonymous.auth = ""
	if rec := anonymous.do("GET", "/ops/timeline/lc-paid", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("without credentials: %d, want 401", rec.Code)
	}
	if len(g.ledger.asked) != 0 {
		t.Errorf("the ledger was asked without credentials: %v", g.ledger.asked)
	}
	if rec := g.do("GET", "/ops/timeline/lc-paid", nil); rec.Code != http.StatusOK {
		t.Errorf("with credentials: %d, want 200", rec.Code)
	}
}

func TestPayment_ServiceDown_IsANoticeNot404(t *testing.T) {
	g, _ := settledPayment(t)
	g.pour.down = true
	rec := g.do("GET", "/ops/timeline/lc-paid", nil)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("a failed read answered 404, which says the payment does not exist")
	}
	mustContain(t, rec.Body.String(), "not reachable")
}

func TestTimeline_RowsLinkToThePaymentPage(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.ledger.holds = []*ledgerv1.Hold{{Id: "h1", LifecycleId: "lc-new", AuthorizedMinor: 42_00, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE,
		CreatedAt: timestamppb.New(testNow), UpdatedAt: timestamppb.New(testNow)}}
	mustContain(t, g.do("GET", "/ops/timeline", nil).Body.String(), `href="/ops/timeline/lc-new"`)
}
