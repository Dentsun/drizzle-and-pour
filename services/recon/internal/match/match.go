// Package match holds recon's checks as pure functions over what the other services report for one business date:
// clearing records against ledger transactions, the batch against its transfer and the network's advice, and ledger
// assets against chain balances.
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
)

// Advice is the network's settlement advice for the date.
type Advice struct {
	NetMinor          int64  `json:"net_minor"`
	SettlementAddress string `json:"settlement_address"`
}

// Assets are the ledger's posted USDC asset balances, in cents.
type Assets struct {
	TreasuryUSDCMinor int64
	DepositUSDCMinor  int64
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
	Ledger         Assets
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
	return out
}

// records matches each posted record with its ledger transaction's network_payable leg: a purchase credits it the
// amount less interchange, a refund debits it the amount. An unknown_card record was never posted and pour already
// raised it.
func records(d Day) []Finding {
	var out []Finding
	for _, r := range d.Records {
		if r.GetStatus() != "posted" {
			continue
		}
		want := r.GetAmountMinor() - r.GetInterchangeMinor()
		if r.GetKind() == "refund" {
			want = -r.GetAmountMinor()
		}
		ref := fmt.Sprintf("%s:%d", r.GetFileId(), r.GetSeq())
		tx, ok := d.NetworkPayable[r.GetLedgerTransactionId()]
		if !ok {
			out = append(out, Finding{UnmatchedClearing, ref, "no ledger transaction on network_payable"})
			continue
		}
		if got := networkPayableCredit(tx); got != want {
			out = append(out, Finding{UnmatchedClearing, ref, fmt.Sprintf("network_payable %d minor, record %d minor", got, want)})
		}
	}
	return out
}

func networkPayableCredit(tx *ledgerv1.Transaction) int64 {
	var sum int64
	for _, e := range tx.GetEntries() {
		if e.GetAccountCode() != "network_payable" {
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
