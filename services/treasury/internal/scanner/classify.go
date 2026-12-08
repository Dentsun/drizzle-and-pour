package scanner

import (
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

// Kinds of a stored Transfer log.
const (
	KindDeposit    = "deposit"
	KindCapital    = "capital"
	KindSuspenseIn = "suspense_in"
	KindSweep      = "sweep"
	KindRamp       = "ramp"
)

// Classify names a token Transfer log by its recipient first, then its sender. To a deposit address it is a customer
// deposit, whoever sent it. To treasury it is the sweep's own leg from a deposit address, a Ramp order's transfer from
// the ramp provider (never the zero address, which mints), capital from a capital source, and suspense from anyone
// else. Any other recipient is not ours (ok false).
func Classify(to, from, treasury common.Address, toIsDepositAddress, fromIsDepositAddress bool, capital []common.Address, provider common.Address) (kind string, ok bool) {
	switch {
	case toIsDepositAddress:
		return KindDeposit, true
	case to != treasury:
		return "", false
	case fromIsDepositAddress:
		return KindSweep, true
	case provider != (common.Address{}) && from == provider:
		return KindRamp, true
	case slices.Contains(capital, from):
		return KindCapital, true
	default:
		return KindSuspenseIn, true
	}
}

// posting is the ledger posting type, idempotency-key prefix and accounts of a kind that is posted. A deposit credits
// its customer's account, named by the deposit address row.
var posting = map[string]struct{ typ, prefix, debit, credit string }{
	KindDeposit:    {"deposit_usdc", "dep:", "deposit_usdc", ""},
	KindCapital:    {"capital", "cap:", "treasury_usdc", "equity_capital"},
	KindSuspenseIn: {"suspense_in", "sus:", "treasury_usdc", "suspense"},
}
