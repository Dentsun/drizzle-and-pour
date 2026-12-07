package transfer

import (
	"slices"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
)

// fees are one attempt's EIP-1559 fee cap and tip, in wei.
type fees struct{ MaxFee, Tip int64 }

// nextFees are a stuck attempt's replacement fees: each is the largest of the previous ×1.25 rounded up, the previous
// plus 1, and the node's suggestion. A node replaces a pooled transaction only for strictly higher fees, so a tip of 0
// must rise too.
func nextFees(prev, suggested fees) (maxFee, tip int64) {
	bump := func(p, s int64) int64 { return max((p*5+3)/4, p+1, s) }
	return bump(prev.MaxFee, suggested.MaxFee), bump(prev.Tip, suggested.Tip)
}

type verdict string

const (
	verdictPending   verdict = "pending"   // mined, not yet final
	verdictResubmit  verdict = "resubmit"  // no receipt yet: send the latest raw transaction again and wait
	verdictStuck     verdict = "stuck"     // no receipt for too long: sign a new attempt with higher fees
	verdictConfirmed verdict = "confirmed" // final and succeeded
	verdictReverted  verdict = "reverted"  // final and reverted
	verdictForeign   verdict = "foreign"   // our nonce is used at the confirmed height by none of our hashes
)

// observation is one look at the chain for a transfer. Mined, Succeeded and Block come from the receipt of whichever
// stored hash has one. ConfirmedNonce is treasury's nonce at the confirmed height, never the newest block, so a reorg
// between two reads cannot make our own transaction look foreign. SubmittedAt is the latest attempt's first send,
// FirstSubmittedAt attempt 1's, and Attempts the number signed.
type observation struct {
	Mined, Succeeded bool
	Block, Head      uint64
	Nonce            uint64
	ConfirmedNonce   uint64
	SubmittedAt, Now time.Time
	FirstSubmittedAt time.Time
	Attempts         int
}

// confirmations counts the receipt's block as the first: mined at b, it has 1 at head b.
func confirmations(block, head uint64) int {
	if head < block {
		return 0
	}
	return int(head - block + 1) //nolint:gosec // G115: a confirmation count is far below 2^63
}

// ConfirmedHeight is the newest block with need confirmations at head, floor 0.
func ConfirmedHeight(head uint64, need int) uint64 {
	if head < uint64(need-1) { //nolint:gosec // G115: need is at least 1 (config)
		return 0
	}
	return head - uint64(need-1) //nolint:gosec // G115: as above
}

// classify decides what one observation means. A revert is final only at need confirmations, like a success: until
// then a reorg can still take it away.
func classify(o observation, need int, stuckAfter time.Duration) verdict {
	switch {
	case o.Mined && confirmations(o.Block, o.Head) < need:
		return verdictPending
	case o.Mined && o.Succeeded:
		return verdictConfirmed
	case o.Mined:
		return verdictReverted
	case o.ConfirmedNonce > o.Nonce:
		return verdictForeign
	case o.Now.Sub(o.SubmittedAt) >= stuckAfter:
		return verdictStuck
	default:
		return verdictResubmit
	}
}

// waitExhausted reports whether a transfer that is not final yet must end unverified: no confirmation within
// confirmTimeout of attempt 1's first send, or stuck with maxAttempts already signed.
func waitExhausted(v verdict, o observation, confirmTimeout time.Duration, maxAttempts int) bool {
	if v != verdictPending && v != verdictResubmit && v != verdictStuck {
		return false
	}
	return o.Now.Sub(o.FirstSubmittedAt) >= confirmTimeout || (v == verdictStuck && o.Attempts >= maxAttempts)
}

// minedHash is a stored hash that has a receipt. LogOK is whether checkTransferLog passes; it is read for the transfer's
// own attempts only.
type minedHash struct {
	Hash             string
	Block            uint64
	Succeeded, LogOK bool
}

// rechecked is one read-only look at an unverified transfer: the receipts of its signed attempts (Original) and of its
// cancel's (Cancel, on the same nonce), whether a cancel row exists, and the transfer's nonce against the sender's
// nonce at the newest block and at the confirmed height.
type rechecked struct {
	Need                      int
	Head                      uint64
	Nonce                     uint64
	HeadNonce, ConfirmedNonce uint64
	Original, Cancel          []minedHash
	CancelExists              bool
}

type resolution string

const (
	resolveStillPending     resolution = "still_pending"
	resolveConfirm          resolution = "confirm"
	resolveBadReceipt       resolution = "bad_receipt"
	resolveFail             resolution = "fail"
	resolveCancelled        resolution = "cancelled"
	resolveNonceUsed        resolution = "nonce_used"
	resolveCancelUnverified resolution = "cancel_unverified"
	resolveSendCancel       resolution = "cancel"
)

// decide is what an operator's CancelUnverified does with one recheck; the first rule that matches wins, and the
// returned hash is the final one the resolution rests on. The transfer and its cancel share a nonce, so at most one of
// their hashes is ever final. A transaction in the node's pool is not pending here: nothing can see it, and the
// cancel's higher fees replace it.
func decide(r rechecked) (resolution, minedHash) {
	for _, m := range slices.Concat(r.Original, r.Cancel) {
		if confirmations(m.Block, r.Head) < r.Need {
			return resolveStillPending, minedHash{}
		}
	}
	if len(r.Original) > 0 {
		m := r.Original[0]
		switch {
		case m.Succeeded && m.LogOK:
			return resolveConfirm, m
		case m.Succeeded:
			return resolveBadReceipt, minedHash{}
		default:
			return resolveFail, m
		}
	}
	switch {
	case len(r.Cancel) > 0:
		return resolveCancelled, r.Cancel[0]
	case r.ConfirmedNonce > r.Nonce:
		return resolveNonceUsed, minedHash{}
	case r.HeadNonce > r.Nonce:
		return resolveStillPending, minedHash{}
	case r.CancelExists:
		return resolveCancelUnverified, minedHash{}
	}
	return resolveSendCancel, minedHash{}
}

const dateLayout = "2006-01-02"

// SettlementDate is the business date of a settlement key, "settlement:<YYYY-MM-DD>" or an operator's retry
// "settlement:<YYYY-MM-DD>:<n>", and false for any other key.
func SettlementDate(key string) (string, bool) {
	date, _, ok := settlementkey.Parse(key)
	return date, ok
}

// businessDate is the date a transfer.failed event carries: a settlement's or a Ramp order's ("ramp:liq:<date>") own
// date, otherwise the UTC day of now.
func businessDate(key string, now time.Time) string {
	if date, ok := SettlementDate(key); ok {
		return date
	}
	if date, ok := strings.CutPrefix(key, "ramp:liq:"); ok {
		if _, err := time.Parse(dateLayout, date); err == nil {
			return date
		}
	}
	return now.UTC().Format(dateLayout)
}
