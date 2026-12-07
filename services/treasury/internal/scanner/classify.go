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
)

// Classify names a token Transfer log by its recipient first, then its sender. To a deposit address it is a customer
// deposit, whoever sent it. To treasury it is the sweep's own leg from a deposit address, capital from a capital source,
// and suspense from anyone else. Any other recipient is not ours (ok false).
func Classify(to, from, treasury common.Address, toIsDepositAddress, fromIsDepositAddress bool, capital []common.Address) (kind string, ok bool) {
	switch {
	case toIsDepositAddress:
		return KindDeposit, true
	case to != treasury:
		return "", false
	case fromIsDepositAddress:
		return KindSweep, true
	case slices.Contains(capital, from):
		return KindCapital, true
	default:
		return KindSuspenseIn, true
	}
}

// posting is the ledger posting type and idempotency-key prefix of a kind that is posted.
var posting = map[string]struct{ typ, prefix string }{
	KindDeposit:    {"deposit_usdc", "dep:"},
	KindCapital:    {"capital", "cap:"},
	KindSuspenseIn: {"suspense_in", "sus:"},
}
