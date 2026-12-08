//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The settlement scenarios close days whose nets are paid in USDC on the stack's Anvil. network-sim marks the oldest
// unpaid day with an equal net as settled, so each day here has a net no other scenario uses. The fault days, which a
// failed run leaves unpaid on a stack that stays up, get a random net, so a rerun's payment is not matched to them. They
// run after the clearing scenarios (file order) and before the treasury ones, and the off-ledger outflow, which recon
// sees as an asset break on the date it reconciles, is undone before the subtest ends.

// settledDay closes the open day and fails unless pour paid and posted its net.
func settledDay(t *testing.T) harness.Day {
	t.Helper()
	d := stack.CloseDay(t)
	if d.Batch.GetStatus() != "settled" {
		t.Fatalf("%s is %s (%s) with net %d, want settled", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetBlockReason(), d.Batch.GetNetMinor())
	}
	return d
}

// awaitNetworkSettled waits until network-sim's wallet has the date's payment at 10 confirmations.
func awaitNetworkSettled(t *testing.T, date string) harness.NetworkSettlement {
	t.Helper()
	var got harness.NetworkSettlement
	harness.Eventually(t, "network-sim confirms "+date+" was paid", chainWait, func() bool {
		got = stack.NetworkSettlement(t, date)
		return got.Settled
	})
	return got
}

func describe(exs []*reconv1.Exception) []string {
	var out []string
	for _, e := range exs {
		out = append(out, fmt.Sprintf("%s(%s %q: %s)", e.GetType(), e.GetStatus(), e.GetRef(), e.GetDetail()))
	}
	return out
}

// wantReconClean runs recon for a paid date under a key of the test's own and wants nothing opened, nothing in flight
// and no exception on the date.
func wantReconClean(t *testing.T, date string) {
	t.Helper()
	awaitNetworkSettled(t, date)
	run := stack.Reconcile(t, date)
	if run.GetExceptionsOpened() != 0 || len(run.GetPending()) != 0 {
		t.Errorf("recon run %d of %s opened %d exceptions with %d items in flight, want none", run.GetRunNo(), date, run.GetExceptionsOpened(), len(run.GetPending()))
	}
	if exs := stack.Exceptions(t, date); len(exs) != 0 {
		t.Errorf("exceptions on %s: %v, want none", date, describe(exs))
	}
}

// awaitException waits for recon to list an exception of a type on a date; events reach it through Kafka.
func awaitException(t *testing.T, date, typ string) *reconv1.Exception {
	t.Helper()
	var found *reconv1.Exception
	harness.Eventually(t, "recon lists "+typ+" on "+date, 90*time.Second, func() bool {
		for _, e := range stack.Exceptions(t, date) {
			if e.GetType() == typ {
				found = e
				return true
			}
		}
		return false
	})
	return found
}

// resolveAll closes every open exception of a date with drizzlectl resolve, as an operator who fixed the cause does.
func resolveAll(t *testing.T, date, note string) {
	t.Helper()
	for _, e := range stack.Exceptions(t, date) {
		if e.GetStatus() == "open" {
			stack.DrizzleCtl(t, "resolve", "--id", e.GetId(), "--note", note)
		}
	}
	for _, e := range stack.Exceptions(t, date) {
		if e.GetStatus() != "resolved" {
			t.Errorf("exception %s %s is %s after resolve, want resolved", e.GetId(), e.GetType(), e.GetStatus())
		}
	}
}

// transferLogs lists the token's Transfer logs from one address to another since block from.
func transferLogs(t *testing.T, chain *anviltest.Anvil, from uint64, sender, to common.Address) []types.Log {
	t.Helper()
	logs, err := chain.Client.FilterLogs(context.Background(), ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from), Addresses: []common.Address{chain.Token},
		Topics: [][]common.Hash{{usdc.TransferTopic()}, {common.BytesToHash(sender.Bytes())}, {common.BytesToHash(to.Bytes())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

// treasuryCents is treasury's USDC at its newest block with 10 confirmations, the balance its liquidity check reads.
func treasuryCents(t *testing.T) int64 {
	t.Helper()
	var base int64
	harness.Eventually(t, "treasury reports its balances", time.Minute, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		b, err := stack.Treasury.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
		base = b.GetTreasuryBase()
		return err == nil
	})
	cents, _ := usdc.SplitBase(base)
	return cents
}

// envCents reads a cents setting the stack shares with the test's environment, else the services' default.
func envCents(t *testing.T, key string, def int64) int64 {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t.Fatalf("%s=%q is not a whole number of cents", key, v)
	}
	return n
}

func dollars(cents int64) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) }

// Day close settles on chain: two purchases with interchange and a refund of an earlier day's purchase, under the rule
// table. The earlier $31.70 earned 48 cents (category, 1.19% + 10), so its $5.00 refund takes back 8 (half up of 7.57).
// The two purchases earn 23 (small ticket, $12.30) and 36 (category, $22.10). Pour's net equals the advice, one USDC
// transfer of net*10_000 base units goes from treasury to the settlement address and is the one treasury and pour name,
// network-sim says it was paid, the day nets network_payable to zero, the ledger earns the interchange less the take-back,
// recon finds nothing and the trial balance is zero.
func TestScenario_DayCloseSettlesOnChain(t *testing.T) {
	chain := attachChain(t)
	treasury, settlement := stack.TreasuryAddress(t), allowedRecipient(chain)
	withInterchange(t, "rules")
	cust, c := funded(t, 20000)
	earlier := tapped(t, c, 3170)
	stack.Capture(t, earlier.LifecycleID, 3170, true)
	settledDay(t)

	a, b := tapped(t, c, 1230), tapped(t, c, 2210)
	stack.Capture(t, a.LifecycleID, 1230, true)
	stack.Capture(t, b.LifecycleID, 2210, true)
	stack.Refund(t, earlier.LifecycleID, 500)
	before, _ := stack.LedgerPosted(t)
	from := head(t, chain)

	d := settledDay(t)
	const (
		wantInterchange = 23 + 36 - 8 // the purchases' interchange less the refund's take-back
		wantNet         = 1230 + 2210 - 500 - wantInterchange
	)
	if advice := stack.SettlementAdviceNet(t, d.BusinessDate); d.Batch.GetNetMinor() != wantNet || advice != wantNet || d.NetMinor != wantNet {
		t.Errorf("net: pour %d, advice %d, network-sim %d, want %d in all three", d.Batch.GetNetMinor(), advice, d.NetMinor, wantNet)
	}
	tr, ok := transfer(t, "settlement:"+d.BusinessDate)
	if !ok || tr.GetStatus() != "confirmed" || tr.GetAmountBase() != usdc.BaseFromCents(wantNet) || common.HexToAddress(tr.GetTo()) != settlement ||
		!strings.EqualFold(tr.GetTxHash(), d.Batch.GetTxHash()) {
		t.Fatalf("transfer %+v (batch tx %s), want a confirmed %d base units to %s with the batch's hash", tr, d.Batch.GetTxHash(), usdc.BaseFromCents(wantNet), settlement)
	}
	logs := transferLogs(t, chain, from, treasury, settlement)
	if len(logs) != 1 || !strings.EqualFold(logs[0].TxHash.Hex(), tr.GetTxHash()) {
		t.Fatalf("%d Transfer logs from treasury to the settlement address since block %d, want exactly the one of %s (INV-7)", len(logs), from, tr.GetTxHash())
	}
	if _, _, base, err := usdc.UnpackTransferLog(logs[0]); err != nil || base != usdc.BaseFromCents(wantNet) {
		t.Errorf("the log moves %d base units (%v), want %d", base, err, usdc.BaseFromCents(wantNet))
	}
	if ns := awaitNetworkSettled(t, d.BusinessDate); !strings.EqualFold(ns.TxHash, tr.GetTxHash()) || ns.NetMinor != wantNet {
		t.Errorf("network-sim settled %s with %s for %d, want %s for %d", d.BusinessDate, ns.TxHash, ns.NetMinor, tr.GetTxHash(), wantNet)
	}
	if moved := delta(t, before, "network_payable"); moved != 0 {
		t.Errorf("the day moved network_payable by %d, want 0: cleared and paid", moved)
	}
	if earned := delta(t, before, "interchange_revenue"); earned != wantInterchange {
		t.Errorf("the day earned %d of interchange revenue, want %d: the purchases' less the refund's take-back", earned, wantInterchange)
	}
	wantReconClean(t, d.BusinessDate)
	wantBalancedLedger(t)
	wantBalance(t, cust, 20000-3170-1230-2210+500, 0)
}

// Recon on a clean day: a paid day opens nothing, lists nothing in flight, and a second run under another key finds
// the same.
func TestScenario_ReconCleanDay(t *testing.T) {
	_, c := funded(t, 10000)
	tap := tapped(t, c, 1871)
	stack.Capture(t, tap.LifecycleID, 1871, true)
	d := settledDay(t)

	wantReconClean(t, d.BusinessDate)
	again := stack.Reconcile(t, d.BusinessDate)
	if again.GetRunNo() < 2 || again.GetExceptionsOpened() != 0 {
		t.Errorf("rerun %d opened %d, want a later run that opens nothing", again.GetRunNo(), again.GetExceptionsOpened())
	}
	wantTimelineStages(t, tap.LifecycleID, d.BusinessDate)
	wantBalancedLedger(t)
}

// wantTimelineStages reads what the ops timeline reads for a payment on a settled, reconciled day, each from the service
// that owns it: a posted clearing record on the date (cleared), the date's batch settled, a recon run for the date, and
// no open exception naming the payment (reconciled). The hold is captured, which the caller's Capture made so.
func wantTimelineStages(t *testing.T, lifecycleID, date string) {
	t.Helper()
	var posted []string
	for _, r := range stack.ClearingRecords(t, lifecycleID) {
		if r.GetStatus() == "posted" {
			posted = append(posted, r.GetBusinessDate())
		}
	}
	if len(posted) != 1 || posted[0] != date {
		t.Errorf("payment %s has posted clearing records on %v, want one on %s (cleared)", lifecycleID, posted, date)
	}
	if got := stack.Batch(t, date).GetStatus(); got != "settled" {
		t.Errorf("%s is %s, want settled", date, got)
	}
	if run := stack.LatestRun(t, date); run.GetBusinessDate() != date || run.GetRunNo() < 1 {
		t.Errorf("recon's latest run for %s is %v, want a run for the date", date, run)
	}
	if open := stack.OpenExceptionsFor(t, date, lifecycleID); len(open) != 0 {
		t.Errorf("open exceptions naming %s: %v, want none (reconciled)", lifecycleID, describe(open))
	}
}

// Shortfall the bank cannot cover, then a top-up: a day whose net is more than treasury holds above its buffer starts a
// Ramp order for the difference, and the bank holds less than that, so its debit is refused three times and the order
// fails. The day blocks as liquidity_shortfall with ramp_failed open and no transfer requested; once drizzlectl's top-up
// is confirmed and the operator resumes the day, it pays without a second order. The top-up leaves treasury at its float
// again, so reruns on a stack that is still up do not drift.
func TestScenario_ShortfallThenTopUp(t *testing.T) {
	_, c := funded(t, 100)
	have := treasuryCents(t)
	buffer := envCents(t, "DRIZZLE_TREASURY_BUFFER_MINOR", 5000)
	net := have - buffer + stack.Statement(t).ClosingMinor + 777
	if limit := envCents(t, "DRIZZLE_SIGNER_CAP_MINOR", 10_000_000); net <= 0 || net > limit {
		t.Fatalf("treasury holds %d cents, so the shortfall net would be %d, outside 1 to the signer cap %d: restart the stack (make down)", have, net, limit)
	}
	stack.ForcePost(t, c, net, "5814", coffeeShop)

	d := stack.CloseDay(t)
	if d.Batch.GetStatus() != "blocked" || d.Batch.GetBlockReason() != "liquidity_shortfall" {
		t.Fatalf("%s is %s (%s) with net %d, want blocked by liquidity_shortfall", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetBlockReason(), d.Batch.GetNetMinor())
	}
	if tr, ok := transfer(t, "settlement:"+d.BusinessDate); ok {
		t.Fatalf("transfer %+v requested while short, want none", tr)
	}
	awaitException(t, d.BusinessDate, "ramp_failed")

	stack.DrizzleCtl(t, "treasury", "topup", "--amount", dollars(net+buffer+treasuryFloatCents-have))
	// A resume while treasury is still short would re-arm the failed order instead.
	harness.Eventually(t, "the top-up is confirmed", chainWait, func() bool { return treasuryCents(t) >= net+buffer })
	stack.DrizzleCtl(t, "resume-day", "--date", d.BusinessDate)
	harness.Eventually(t, d.BusinessDate+" settles after the top-up and resume-day", chainWait, func() bool {
		return stack.Batch(t, d.BusinessDate).GetStatus() == "settled"
	})
	if tr, ok := transfer(t, "settlement:"+d.BusinessDate); !ok || tr.GetStatus() != "confirmed" || tr.GetAmountBase() != usdc.BaseFromCents(net) {
		t.Errorf("transfer %+v, want a confirmed %d base units", tr, usdc.BaseFromCents(net))
	}
	awaitNetworkSettled(t, d.BusinessDate)
	for _, e := range stack.Statement(t).Entries {
		if e.Kind == "debit" && e.Ref == "ramp:liq:"+d.BusinessDate {
			t.Errorf("bank debit %+v for the failed order, want none: the bank refused it", e)
		}
	}
	// The failed ramp stays open until someone closes it, like the force post that made the day.
	for _, e := range stack.Exceptions(t, d.BusinessDate) {
		if e.GetType() != "ramp_failed" && e.GetType() != "force_post" {
			t.Errorf("unexpected exception %v on %s", describe([]*reconv1.Exception{e}), d.BusinessDate)
		}
	}
	resolveAll(t, d.BusinessDate, "e2e: treasury topped up, the day paid")
	if run := stack.Reconcile(t, d.BusinessDate); run.GetExceptionsOpened() != 0 {
		t.Errorf("recon after the top-up opened %d exceptions, want none", run.GetExceptionsOpened())
	}
	wantBalancedLedger(t)
}

// Recon faults: a bad control total is rejected with nothing posted and its exception listed; an advice 100 cents off
// blocks the day with no transfer until the fault is cleared and resume-day settles it; and USDC leaving treasury
// without a ledger entry is an asset_break on the next run.
func TestScenario_ReconFaults(t *testing.T) {
	t.Cleanup(func() { stack.SetFaults(t, map[string]any{}) })
	var badFileDate, adviceDate string

	t.Run("bad control total", func(t *testing.T) {
		cust, c := funded(t, 10000)
		amount := 1000 + rand.Int64N(4000) //nolint:gosec // a test amount, not a secret
		tap := tapped(t, c, amount)
		stack.Capture(t, tap.LifecycleID, amount, true)
		stack.SetFaults(t, map[string]any{"bad_control_total": true})
		d := stack.CloseDay(t)
		badFileDate = d.BusinessDate
		if d.Batch.GetStatus() != "blocked" {
			t.Fatalf("%s is %s, want blocked", d.BusinessDate, d.Batch.GetStatus())
		}
		if recs := stack.Records(t, d.BusinessDate); len(recs) != 0 {
			t.Errorf("%d records stored from a rejected file, want none", len(recs))
		}
		wantBalance(t, cust, 10000, amount)
		ex := awaitException(t, d.BusinessDate, "bad_file")
		if out := stack.DrizzleCtl(t, "exceptions", "--date", d.BusinessDate); !strings.Contains(out, ex.GetId()+" "+d.BusinessDate+" bad_file open") {
			t.Errorf("drizzlectl exceptions printed %q, want the open bad_file", out)
		}

		stack.SetFaults(t, map[string]any{})
		if b := stack.ReSettle(t, d.BusinessDate); b.GetStatus() != "settled" {
			t.Fatalf("the corrected file for %s is %s, want settled", d.BusinessDate, b.GetStatus())
		}
		wantBalance(t, cust, 10000-amount, 0)
		resolveAll(t, d.BusinessDate, "e2e: the network resent a correct file")
	})

	t.Run("advice offset", func(t *testing.T) {
		_, c := funded(t, 10000)
		amount := 5000 + rand.Int64N(4000) //nolint:gosec // a test amount, not a secret
		tap := tapped(t, c, amount)
		stack.Capture(t, tap.LifecycleID, amount, true)
		stack.SetFaults(t, map[string]any{"advice_offset_minor": 100})
		d := stack.CloseDay(t)
		adviceDate = d.BusinessDate
		if d.Batch.GetStatus() != "blocked" || d.Batch.GetBlockReason() != "advice_mismatch" || d.Batch.GetAdviceNetMinor() != amount+100 {
			t.Fatalf("%s is %s (%s) with advice %d, want blocked by advice_mismatch with advice %d", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetBlockReason(), d.Batch.GetAdviceNetMinor(), amount+100)
		}
		if tr, ok := transfer(t, "settlement:"+d.BusinessDate); ok {
			t.Fatalf("transfer %+v requested on a mismatched advice, want none", tr)
		}
		awaitException(t, d.BusinessDate, "advice_mismatch")

		stack.SetFaults(t, map[string]any{})
		stack.DrizzleCtl(t, "resume-day", "--date", d.BusinessDate)
		harness.Eventually(t, d.BusinessDate+" settles after resume-day", chainWait, func() bool {
			return stack.Batch(t, d.BusinessDate).GetStatus() == "settled"
		})
		awaitNetworkSettled(t, d.BusinessDate)
		resolveAll(t, d.BusinessDate, "e2e: the network corrected its advice")
	})

	t.Run("off-ledger outflow", func(t *testing.T) {
		if adviceDate == "" || badFileDate == "" {
			t.Skip("needs the two paid days above")
		}
		chain := attachChain(t)
		treasury := stack.TreasuryAddress(t)
		// One USDC leaves treasury with no transaction, so treasury's nonce and the scanner are untouched; it comes back
		// before the subtest ends, so later scenarios see the chain and the books agree again.
		chain.SetBalanceOf(treasury, chain.BalanceOf(treasury)-usdc.BaseFromCents(100))
		restored := false
		restore := func() {
			if !restored {
				chain.SetBalanceOf(treasury, chain.BalanceOf(treasury)+usdc.BaseFromCents(100))
				restored = true
			}
		}
		t.Cleanup(restore)
		waitBlocks(t, chain, 11) // recon reads the chain 10 blocks back

		// Pour's own run of the date may come first and open it; either way the next run finds the break.
		stack.Reconcile(t, adviceDate)
		ex := awaitException(t, adviceDate, "asset_break")

		restore()
		waitBlocks(t, chain, 11)
		stack.Reconcile(t, badFileDate)
		for _, e := range stack.Exceptions(t, badFileDate) {
			if e.GetType() == "asset_break" {
				t.Errorf("asset_break on %s after the USDC came back: %v", badFileDate, describe([]*reconv1.Exception{e}))
			}
		}
		stack.DrizzleCtl(t, "resolve", "--id", ex.GetId(), "--note", "e2e: simulated outflow, balance restored")
	})
	wantBalancedLedger(t)
}
