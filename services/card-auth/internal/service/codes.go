package service

import (
	"crypto/rand"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
)

// Response codes (ADR 0030).
const (
	codeApproved       = "00"
	codeDoNotHonor     = "05"
	codeInvalidTxn     = "12"
	codeInvalidAmount  = "13"
	codeNoSuchCard     = "14"
	codeFormatError    = "30"
	codeNoFunds        = "51"
	codeExpired        = "54"
	codeNotPermitted   = "57"
	codeOverLimit      = "61"
	codeInactive       = "62"
	codeIssuerTimeout  = "91"
	codeSystemMalfunct = "96"
)

// Message kinds stored in auth_messages.kind.
const (
	kindAuth      = "auth"
	kindIncrement = "increment"
	kindReversal  = "reversal"
)

// authKind reads DE48: absent, FIN or EST is an authorization, INC an incremental, anything else is a format error.
func authKind(de48 string) (kind string, ok bool) {
	switch de48 {
	case "", "FIN", "EST":
		return kindAuth, true
	case "INC":
		return kindIncrement, true
	}
	return "", false
}

// declineCode maps a policy decline reason to its response code. A reason policy has no code for is 96.
func declineCode(r commonv1.Reason) string {
	switch r {
	case commonv1.Reason_REASON_CARD_NOT_FOUND:
		return codeNoSuchCard
	case commonv1.Reason_REASON_CARD_INACTIVE:
		return codeInactive
	case commonv1.Reason_REASON_CARD_EXPIRED, commonv1.Reason_REASON_SPENDER_EXPIRED:
		return codeExpired
	case commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED:
		return codeInvalidTxn
	case commonv1.Reason_REASON_MCC_BLOCKED, commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED:
		return codeNotPermitted
	case commonv1.Reason_REASON_LIMIT_EXCEEDED:
		return codeOverLimit
	case commonv1.Reason_REASON_LIFECYCLE_REVERSED:
		return codeDoNotHonor
	}
	return codeSystemMalfunct
}

// ledgerRefusalCode maps a typed ledger refusal to its response code: no funds is 51, a reversed lifecycle or a hold
// that is missing or no longer active is 05, any other refusal is 96.
func ledgerRefusalCode(r commonv1.Reason) string {
	switch r {
	case commonv1.Reason_REASON_INSUFFICIENT_FUNDS:
		return codeNoFunds
	case commonv1.Reason_REASON_LIFECYCLE_REVERSED, commonv1.Reason_REASON_HOLD_NOT_FOUND, commonv1.Reason_REASON_HOLD_NOT_ACTIVE:
		return codeDoNotHonor
	}
	return codeSystemMalfunct
}

// newApprovalCode is DE38: six characters of [A-Z0-9], from crypto/rand. rand.Text draws [A-Z2-7] uniformly.
func newApprovalCode() string { return rand.Text()[:6] }

// releasePlan says what a reversal asks of the ledger. ledgerAmount is the ReleaseHold amount (0 releases all that
// remains), released is what the reversal takes off the lifecycle's running total.
type releasePlan struct {
	call         bool
	ledgerAmount int64
	released     int64
}

// planRelease turns the lifecycle's total and DE95's new total into a plan. No DE95 or a new total of 0 is a full
// release, which still calls the ledger when nothing is held, so a reversal that arrives first leaves its tombstone.
// A partial release of 0 or less must not reach the ledger, where 0 would mean release all.
func planRelease(total, newTotal int64, hasNewTotal bool) releasePlan {
	if !hasNewTotal || newTotal == 0 {
		return releasePlan{call: true, ledgerAmount: 0, released: total}
	}
	if r := total - newTotal; r > 0 {
		return releasePlan{call: true, ledgerAmount: r, released: r}
	}
	return releasePlan{}
}
