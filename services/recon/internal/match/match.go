// Package match holds recon's checks as pure functions over what the other services report for one business date:
// clearing records against ledger transactions, the batch against its transfer and the network's advice, ledger
// assets against chain balances and the bank's statement, and customer balances against what backs them.
package match

import (
	"fmt"
	"strings"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
)

// BasePerCent is USDC base units (6 decimals) per cent.
// shortcut: a local constant because platform/usdc is not on this branch's base; use usdc.BaseFromCents once it is.
const BasePerCent = 10_000

// Exception types recon's own checks open.
const (
	UnmatchedClearing     = "unmatched_clearing"
	BatchTransferMismatch = "batch_transfer_mismatch"
	AdviceMismatch        = "advice_mismatch"
	AssetBreak            = "asset_break"
	PendingStale          = "pending_stale"
	BankMismatch          = "bank_mismatch"
	BackingShortfall      = "backing_shortfall"
)

// Advice is the network's settlement advice for the date.
type Advice struct {
	NetMinor          int64  `json:"net_minor"`
	SettlementAddress string `json:"settlement_address"`
}

// Balances are the ledger's posted balances the checks use, in cents, from one trial balance.
type Balances struct {
	TreasuryUSDCMinor  int64
	DepositUSDCMinor   int64
	BankCashMinor      int64
	RampInTransitMinor int64
	// CustomerMinor sums the customer accounts' credit balances. An overdrawn account owes Drizzle, so it adds nothing
	// and never offsets what Drizzle owes the others.
	CustomerMinor int64
}

// LedgerBalances picks the balances out of a trial balance's accounts.
func LedgerBalances(accounts []*ledgerv1.Balance) Balances {
	var b Balances
	for _, a := range accounts {
		posted := a.GetPostedMinor()
		switch code := a.GetAccountCode(); {
		case code == "treasury_usdc":
			b.TreasuryUSDCMinor = posted
		case code == "deposit_usdc":
			b.DepositUSDCMinor = posted
		case code == "bank_cash":
			b.BankCashMinor = posted
		case code == "ramp_in_transit":
			b.RampInTransitMinor = posted
		case strings.HasPrefix(code, "customer:") && posted > 0:
			b.CustomerMinor += posted
		}
	}
	return b
}

// Statement is bank-sim's statement: the balance after every entry so far and the entries of the day asked for.
type Statement struct {
	ClosingBalanceMinor int64            `json:"closing_balance_minor"`
	Entries             []StatementEntry `json:"entries"`
}

// StatementEntry is one bank entry. AmountMinor is signed: a return and a debit are negative.
type StatementEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	AmountMinor int64  `json:"amount_minor"`
	Ref         string `json:"ref"`
}

// Day is everything one run read. Advice and Transfer are nil when the network or treasury has none.
type Day struct {
	Date    string
	Batch   *pourv1.Batch
	Records []*pourv1.ClearingRecord
	// NetworkPayable holds the ledger transactions with an entry on network_payable, by ID.
	NetworkPayable map[string]*ledgerv1.Transaction
	Advice         *Advice
	Transfer       *treasuryv1.Transfer
	Chain          *treasuryv1.GetOnChainBalancesResponse
	Ledger         Balances
	// Bank is nil when recon runs without a bank. BankCash holds the ledger's transactions on bank_cash, read before it.
	Bank     *Statement
	BankCash []*ledgerv1.Transaction
}

// Finding is one difference, before it becomes an exception. Ref is "" for one about the whole day.
type Finding struct {
	Type, Ref, Detail string
}

// Check runs every check and returns the findings in a fixed order.
func Check(d Day) []Finding {
	out := records(d)
	if f, ok := advice(d); ok {
		out = append(out, f)
	}
	if f, ok := settlement(d); ok {
		out = append(out, f)
	}
	if f, ok := assets(d); ok {
		out = append(out, f)
	}
	if f, ok := bank(d); ok {
		out = append(out, f)
	}
	if f, ok := Backing(d.Ledger, d.Chain.GetDustBase()); ok {
		out = append(out, f)
	}
	return out
}

// records matches each posted record with its ledger transaction's network_payable leg: a purchase credits it the
// amount less interchange, a refund debits it the amount less its take-back (ADR 0099). An unknown_card record was
// never posted and pour already raised it.
func records(d Day) []Finding {
	var out []Finding
	for _, r := range d.Records {
		if r.GetStatus() != "posted" {
			continue
		}
		want := r.GetAmountMinor() - r.GetInterchangeMinor()
		if r.GetKind() == "refund" {
			want = -want
		}
		ref := fmt.Sprintf("%s:%d", r.GetFileId(), r.GetSeq())
		tx, ok := d.NetworkPayable[r.GetLedgerTransactionId()]
		if !ok {
			out = append(out, Finding{UnmatchedClearing, ref, lifecycle(r) + "no ledger transaction on network_payable"})
			continue
		}
		if got := credit(tx, "network_payable"); got != want {
			out = append(out, Finding{UnmatchedClearing, ref, lifecycle(r) + fmt.Sprintf("network_payable %d minor, record %d minor", got, want)})
		}
	}
	return out
}

// lifecycle starts a record's detail with its payment, so the ops timeline finds the exception by lifecycle ID.
func lifecycle(r *pourv1.ClearingRecord) string { return "lifecycle " + r.GetLifecycleId() + ": " }

// credit is what tx credits the account, less what it debits it.
func credit(tx *ledgerv1.Transaction, code string) int64 {
	var sum int64
	for _, e := range tx.GetEntries() {
		if e.GetAccountCode() != code {
			continue
		}
		if e.GetDirection() == ledgerv1.Direction_DIRECTION_CREDIT {
			sum += e.GetAmountMinor()
		} else {
			sum -= e.GetAmountMinor()
		}
	}
	return sum
}

// netKnown reports whether the close has computed the day's net, so it can be held against the advice.
func netKnown(b *pourv1.Batch) bool {
	switch b.GetStatus() {
	case "running":
		return false
	case "blocked":
		return b.GetBlockReason() != "bad_file" && b.GetBlockReason() != "unknown_card"
	}
	return true
}

func advice(d Day) (Finding, bool) {
	switch {
	case !netKnown(d.Batch):
		return Finding{}, false
	case d.Advice == nil:
		return Finding{AdviceMismatch, "", "the network has no advice for the date"}, true
	case d.Advice.NetMinor != d.Batch.GetNetMinor():
		return Finding{AdviceMismatch, "", fmt.Sprintf("batch net %d minor, advice %d minor", d.Batch.GetNetMinor(), d.Advice.NetMinor)}, true
	}
	return Finding{}, false
}

// settlement checks a settled day that paid something: exactly one confirmed transfer of the net, to the advice's
// address, under the batch's intent key. A net of zero is settled with no transfer, and receivable or settling days
// have none to check yet.
func settlement(d Day) (Finding, bool) {
	net := d.Batch.GetNetMinor()
	if d.Batch.GetStatus() != "settled" || net <= 0 {
		return Finding{}, false
	}
	t := d.Transfer
	var detail string
	switch {
	case t == nil:
		detail = "no settlement transfer"
	case t.GetStatus() != "confirmed":
		detail = "transfer " + t.GetStatus()
	case t.GetAmountBase() != net*BasePerCent:
		detail = fmt.Sprintf("transfer %d base, net %d base", t.GetAmountBase(), net*BasePerCent)
	case d.Advice == nil || !strings.EqualFold(t.GetTo(), d.Advice.SettlementAddress):
		detail = "transfer recipient is not the advice's settlement address"
	default:
		return Finding{}, false
	}
	ref := d.Batch.GetTransferIntentKey()
	if ref == "" {
		ref = "settlement:" + d.Date
	}
	return Finding{BatchTransferMismatch, ref, detail}, true
}

// assets holds the ledger's USDC, with the dust that is never credited, against the chain at one block (INV-9). In
// flight at that block: a deposit seen but not credited is on chain only; a settlement sent but not posted has left
// the chain only; a sweep moves money between the two addresses summed here, so it changes nothing.
func assets(d Day) (Finding, bool) {
	ledger := (d.Ledger.TreasuryUSDCMinor+d.Ledger.DepositUSDCMinor)*BasePerCent + d.Chain.GetDustBase()
	chain := d.Chain.GetTreasuryBase() + d.Chain.GetDepositAddressesBase()
	var inFlight int64
	for _, p := range d.Chain.GetPending() {
		switch p.GetKind() {
		case "deposit":
			inFlight += p.GetAmountBase()
		case "settlement":
			inFlight -= p.GetAmountBase()
		}
	}
	if chain-ledger == inFlight {
		return Finding{}, false
	}
	return Finding{AssetBreak, "", fmt.Sprintf("ledger %d base, chain %d base, in flight %d base", ledger, chain, inFlight)}, true
}

// ledgerKey is the ledger idempotency key that posts a bank entry: accounts-api posts the ACH webhook's deposit and
// return, and the Ramp workflow posts a debit's ramp_out under the debit's Idempotency-Key plus ":out".
func ledgerKey(e StatementEntry) string {
	switch e.Kind {
	case "transfer":
		return "ach:" + e.ID
	case "return":
		return "achr:" + e.ID
	}
	return e.Ref + ":out"
}

// unposted lists the statement's entries the ledger has not posted on bank_cash yet.
func unposted(d Day) []StatementEntry {
	if d.Bank == nil {
		return nil
	}
	posted := make(map[string]bool, len(d.BankCash))
	for _, tx := range d.BankCash {
		posted[tx.GetIdempotencyKey()] = true
	}
	var out []StatementEntry
	for _, e := range d.Bank.Entries {
		if !posted[ledgerKey(e)] {
			out = append(out, e)
		}
	}
	return out
}

// BankPending is the bank's side of a run's pending items: its entries in flight, in base units.
func BankPending(d Day) []*treasuryv1.Pending {
	var out []*treasuryv1.Pending
	for _, e := range unposted(d) {
		out = append(out, &treasuryv1.Pending{Kind: "bank_" + e.Kind, Ref: e.ID, AmountBase: e.AmountMinor * BasePerCent})
	}
	return out
}

// bank holds the bank's closing balance against the ledger's bank_cash, exact in cents. The bank records an entry
// before the ledger posts it (the ACH webhook, a ramp debit before its ramp_out), so the difference must be what is in
// flight. bank_cash is summed from the same transactions that say what is posted, so a posting that lands mid-run
// counts on both sides or on neither.
func bank(d Day) (Finding, bool) {
	if d.Bank == nil {
		return Finding{}, false
	}
	var ledger, inFlight int64
	for _, tx := range d.BankCash {
		ledger -= credit(tx, "bank_cash")
	}
	for _, e := range unposted(d) {
		inFlight += e.AmountMinor
	}
	if d.Bank.ClosingBalanceMinor-ledger == inFlight {
		return Finding{}, false
	}
	return Finding{BankMismatch, "", fmt.Sprintf("bank %d minor, ledger bank_cash %d minor, in flight %d minor", d.Bank.ClosingBalanceMinor, ledger, inFlight)}, true
}

// Backing checks INV-8 in base units: what customers are owed is at most the USDC held (dust included), the bank's
// cash and the dollars in transit to treasury, all as the ledger books them.
func Backing(b Balances, dustBase int64) (Finding, bool) {
	liabilities := b.CustomerMinor * BasePerCent
	backing := (b.TreasuryUSDCMinor+b.DepositUSDCMinor+b.BankCashMinor+b.RampInTransitMinor)*BasePerCent + dustBase
	if liabilities <= backing {
		return Finding{}, false
	}
	return Finding{BackingShortfall, "", fmt.Sprintf("customer liabilities %d base, backing %d base", liabilities, backing)}, true
}
