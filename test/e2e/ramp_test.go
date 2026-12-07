//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
	"github.com/Dentsun/drizzle-and-pour/test/load"
)

const (
	// rampShortCents is how far treasury is short of the day's net plus its buffer at close.
	rampShortCents = 3000
	// gaugeFresh is how long after a moment a scraped INV-8 sample must be to reflect a check made after it: recon's
	// job checks every minute, the OTel SDK exports every 60 s, and Prometheus scrapes the Collector every 15 s.
	gaugeFresh = 2*time.Minute + 30*time.Second
)

// rampDate is the day the just-in-time ramp settled, for the bank-leg scenario after it.
var rampDate string

// Just-in-time ramp: at close treasury holds $30.00 less than the day's net plus its buffer. One Ramp order buys
// exactly that from the bank: one bank debit under ramp:liq:<date>, no mint, one USDC transfer from the mock provider to
// treasury, ramp_out and ramp_in posted once each. The close then settles on chain, recon finds nothing, no exception is
// open for the day, the ledger's invariant gauge and recon's INV-8 gauge read 1 after the close, and the cardholder's
// account read in usd mode shows no deposit address.
func TestScenario_JustInTimeRamp_SettlesDay(t *testing.T) {
	chain := attachChain(t)
	treasury, provider := stack.TreasuryAddress(t), harness.RampProviderAddress()
	stack.SetInterchange(t, "off")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := stack.FundTreasury(ctx, treasuryFloatCents); err != nil {
		t.Fatal(err)
	}
	// The ramp leaves treasury at its buffer; the scenarios after this one pay from the float.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := stack.FundTreasury(ctx, treasuryFloatCents); err != nil {
			t.Error(err)
		}
	})
	have := treasuryCents(t)
	buffer := envCents(t, "DRIZZLE_TREASURY_BUFFER_MINOR", 5000)
	net := have - buffer + rampShortCents

	// The cardholder's dollars reach the bank by ACH; the ramp draws on them.
	cust := stack.NewCustomer(t)
	c := stack.IssueCard(t, cust)
	stack.PatchCard(t, cust, c, map[string]any{"per_txn_limit_minor": net, "daily_limit_minor": net})
	stack.ProbeUntil(t, c, net, coffeeShop, "51")
	stack.Fund(t, cust, net)
	tap := tapped(t, c, net)
	stack.Capture(t, tap.LifecycleID, net, true)
	before, _ := stack.LedgerPosted(t)
	from := head(t, chain)

	d := settledDay(t)
	settledAt := time.Now()
	rampDate = d.BusinessDate
	if d.Batch.GetNetMinor() != net {
		t.Fatalf("pour's net is %d, want the one purchase of %d", d.Batch.GetNetMinor(), net)
	}
	if tr, ok := transfer(t, "settlement:"+d.BusinessDate); !ok || tr.GetStatus() != "confirmed" || tr.GetAmountBase() != usdc.BaseFromCents(net) {
		t.Fatalf("settlement transfer %+v, want a confirmed %d base units", tr, usdc.BaseFromCents(net))
	}

	orderKey := "ramp:liq:" + d.BusinessDate
	var debits []harness.BankEntry
	for _, e := range stack.Statement(t).Entries {
		if e.Kind == "debit" && e.Ref == orderKey {
			debits = append(debits, e)
		}
	}
	if len(debits) != 1 || debits[0].AmountMinor != -rampShortCents {
		t.Errorf("bank debits under %s: %+v, want one of %d", orderKey, debits, -rampShortCents)
	}
	for code, want := range map[string]int64{"bank_cash": -rampShortCents, "ramp_in_transit": 0, "treasury_usdc": rampShortCents - net, "equity_capital": 0} {
		if got := delta(t, before, code); got != want {
			t.Errorf("%s moved by %d, want %d (ramp_out and ramp_in once, then the settlement; no capital)", code, got, want)
		}
	}

	wantReconClean(t, d.BusinessDate)
	if out := stack.DrizzleCtl(t, "exceptions", "--date", d.BusinessDate, "--open"); strings.TrimSpace(out) != "exceptions 0" {
		t.Errorf("drizzlectl exceptions --open printed %q, want none", out)
	}
	if read := stack.AccountRead(t, cust); !strings.Contains(read, `"mode":"usd"`) || strings.Contains(read, "0x") || strings.Contains(read, "address") {
		t.Errorf("the usd account read is %s, want mode usd and no address", read)
	}
	if body := stack.CustomerDepositAddress(t, cust, http.StatusNotFound); !strings.Contains(body, "not_found") {
		t.Errorf("the deposit-address route in usd answered %s, want not_found", body)
	}

	var gauge string
	harness.Eventually(t, "recon checks INV-8 after the close", gaugeFresh+2*time.Minute, func() bool {
		v, at, ok := stack.NewestSample(t, `drizzle_invariant_ok{invariant="INV-8"}`)
		gauge = v
		return ok && at.After(settledAt.Add(gaugeFresh))
	})
	if gauge != "1" {
		t.Errorf("recon's drizzle_invariant_ok{invariant=\"INV-8\"} is %s after the close, want 1", gauge)
	}

	// Minutes later, still one provider transfer: the order's nonce was never sent twice.
	logs := transferLogs(t, chain, from, provider, treasury)
	if len(logs) != 1 {
		t.Fatalf("%d Transfer logs from the ramp provider to treasury since block %d, want 1", len(logs), from)
	}
	if _, _, base, err := usdc.UnpackTransferLog(logs[0]); err != nil || base != usdc.BaseFromCents(rampShortCents) {
		t.Errorf("the provider's transfer moves %d base units (%v), want %d", base, err, usdc.BaseFromCents(rampShortCents))
	}
	if mints := transferLogs(t, chain, from, common.Address{}, treasury); len(mints) != 0 {
		t.Errorf("%d mints to treasury since block %d, want none: the ramp's USDC comes from the provider", len(mints), from)
	}
	if inv, checked := load.ParseInvariants(stack.LedgerMetrics(t)); !checked || !inv.OK {
		t.Errorf("the ledger's invariants %+v (checked %v), want ledger_invariant_ok 1", inv, checked)
	}
	wantBalancedLedger(t)
}

// Recon's bank leg on the ramp day: bank-sim's closing balance equals the ledger's bank_cash to the cent, and a recon
// run of that day opens nothing and has nothing in flight, the ramp's debit included.
func TestScenario_BankLegClean_OnRampDay(t *testing.T) {
	if rampDate == "" {
		t.Skip("needs the just-in-time ramp day above")
	}
	run := stack.Reconcile(t, rampDate)
	if run.GetExceptionsOpened() != 0 || len(run.GetPending()) != 0 {
		t.Errorf("recon run %d of %s opened %d exceptions with %v in flight, want none", run.GetRunNo(), rampDate, run.GetExceptionsOpened(), run.GetPending())
	}
	for _, e := range stack.Exceptions(t, rampDate) {
		if e.GetType() == "bank_mismatch" {
			t.Errorf("bank_mismatch on %s: %s", rampDate, e.GetDetail())
		}
	}
	posted, _ := stack.LedgerPosted(t)
	if st := stack.Statement(t); st.ClosingMinor != posted["bank_cash"] {
		t.Errorf("bank-sim closes at %d cents, the ledger's bank_cash is %d", st.ClosingMinor, posted["bank_cash"])
	}
}
