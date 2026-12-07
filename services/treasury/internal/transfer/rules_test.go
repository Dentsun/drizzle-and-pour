package transfer

import (
	"testing"
	"time"
)

func TestNextFees_Bumps25PercentRoundedUp(t *testing.T) {
	maxFee, tip := nextFees(fees{MaxFee: 1001, Tip: 101}, fees{MaxFee: 1, Tip: 1})
	if maxFee != 1252 || tip != 127 { // 1251.25 and 126.25, rounded up
		t.Fatalf("next fees = %d, %d, want 1252, 127", maxFee, tip)
	}
}

func TestNextFees_AtLeastNodeSuggestion(t *testing.T) {
	maxFee, tip := nextFees(fees{MaxFee: 1000, Tip: 100}, fees{MaxFee: 5000, Tip: 400})
	if maxFee != 5000 || tip != 400 {
		t.Fatalf("next fees = %d, %d, want the node's 5000, 400", maxFee, tip)
	}
}

func TestNextFees_ZeroTip_StillBumps(t *testing.T) {
	maxFee, tip := nextFees(fees{MaxFee: 3, Tip: 0}, fees{})
	if maxFee != 4 || tip != 1 {
		t.Fatalf("next fees = %d, %d, want 4, 1: each must rise by at least 1", maxFee, tip)
	}
}

var (
	submitted  = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	stuckAfter = 2 * time.Minute
)

func mined(block, head uint64, ok bool) observation {
	return observation{Mined: true, Succeeded: ok, Block: block, Head: head, Nonce: 7, ConfirmedNonce: 7, SubmittedAt: submitted, Now: submitted}
}

func TestClassify_NineConfirmations_Pending(t *testing.T) {
	if v := classify(mined(100, 108, true), 10, stuckAfter); v != verdictPending {
		t.Fatalf("verdict = %s, want pending", v)
	}
}

func TestClassify_TenConfirmations_Confirmed(t *testing.T) {
	if v := classify(mined(100, 109, true), 10, stuckAfter); v != verdictConfirmed {
		t.Fatalf("verdict = %s, want confirmed", v)
	}
}

func TestClassify_RevertedAtTen_Reverted(t *testing.T) {
	if v := classify(mined(100, 108, false), 10, stuckAfter); v != verdictPending {
		t.Fatalf("at 9 confirmations verdict = %s, want pending: a revert can still be reorged away", v)
	}
	if v := classify(mined(100, 109, false), 10, stuckAfter); v != verdictReverted {
		t.Fatalf("verdict = %s, want reverted", v)
	}
}

func unmined(waited time.Duration) observation {
	return observation{Head: 200, Nonce: 7, ConfirmedNonce: 7, SubmittedAt: submitted, Now: submitted.Add(waited)}
}

func TestClassify_NoReceiptBeforeStuckAfter_Resubmit(t *testing.T) {
	if v := classify(unmined(stuckAfter-time.Second), 10, stuckAfter); v != verdictResubmit {
		t.Fatalf("verdict = %s, want resubmit", v)
	}
}

func TestClassify_NoReceiptAfterStuckAfter_Stuck(t *testing.T) {
	if v := classify(unmined(stuckAfter), 10, stuckAfter); v != verdictStuck {
		t.Fatalf("verdict = %s, want stuck", v)
	}
}

func TestClassify_NonceUsedNoReceipt_Foreign(t *testing.T) {
	o := unmined(0)
	o.ConfirmedNonce = 8
	if v := classify(o, 10, stuckAfter); v != verdictForeign {
		t.Fatalf("verdict = %s, want foreign", v)
	}
}

func TestBusinessDate_SettlementKeyElseUTCDay(t *testing.T) {
	now := time.Date(2026, 12, 6, 23, 30, 0, 0, time.FixedZone("UTC-5", -5*3600)) // 2026-12-07 in UTC
	for key, want := range map[string]string{
		"settlement:2026-12-05":        "2026-12-05",
		"cancel:settlement:2026-12-05": "2026-12-07",
		"settlement:2026-13-05":        "2026-12-07",
		"sweep:0xabc:1":                "2026-12-07",
		"ramp:liq:2026-12-04":          "2026-12-04",
		"ramp:liq:2026-12-40":          "2026-12-07",
	} {
		if got := businessDate(key, now); got != want {
			t.Errorf("businessDate(%q) = %s, want %s", key, got, want)
		}
	}
}

const confirmTimeout, maxAttempts = 30 * time.Minute, 5

// waited is a look at a transfer first sent at submitted, d later, with attempts signed.
func waited(d time.Duration, attempts int) observation {
	return observation{FirstSubmittedAt: submitted, Now: submitted.Add(d), Attempts: attempts}
}

func TestWaitExhausted_PastConfirmTimeout_PendingResubmitStuck(t *testing.T) {
	for _, v := range []verdict{verdictPending, verdictResubmit, verdictStuck} {
		if !waitExhausted(v, waited(confirmTimeout, 1), confirmTimeout, maxAttempts) {
			t.Errorf("%s at the confirm timeout: not exhausted, want unverified", v)
		}
		if waitExhausted(v, waited(confirmTimeout-time.Second, 1), confirmTimeout, maxAttempts) {
			t.Errorf("%s a second before the confirm timeout: exhausted, want it to keep waiting", v)
		}
	}
}

func TestWaitExhausted_StuckAtMaxAttempts(t *testing.T) {
	if !waitExhausted(verdictStuck, waited(0, maxAttempts), confirmTimeout, maxAttempts) {
		t.Fatal("stuck with every attempt signed: not exhausted, want unverified instead of another signature")
	}
}

func TestWaitExhausted_FinalVerdictsNever(t *testing.T) {
	for _, v := range []verdict{verdictConfirmed, verdictReverted} {
		if waitExhausted(v, waited(confirmTimeout*10, maxAttempts*2), confirmTimeout, maxAttempts) {
			t.Errorf("%s: exhausted, want a final verdict to win over the timeout and the cap", v)
		}
	}
}

func TestWaitExhausted_StuckBelowCapWithinTimeout_False(t *testing.T) {
	if waitExhausted(verdictStuck, waited(confirmTimeout-time.Second, maxAttempts-1), confirmTimeout, maxAttempts) {
		t.Fatal("stuck below the cap within the timeout: exhausted, want a new attempt")
	}
	for _, v := range []verdict{verdictPending, verdictResubmit} {
		if waitExhausted(v, waited(0, maxAttempts), confirmTimeout, maxAttempts) {
			t.Errorf("%s with every attempt signed: exhausted, want it to keep waiting on the last attempt", v)
		}
	}
}
