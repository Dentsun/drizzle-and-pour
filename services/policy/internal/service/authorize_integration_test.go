//go:build integration

package service_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/service"
)

func TestAuthorize_Approved_ReservesAndReturnsAccounts(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})

	resp := e.mustAuthorize(tap(s, "L1", "000001", 500))

	if !resp.Approved || resp.Reason != commonv1.Reason_REASON_UNSPECIFIED {
		t.Fatalf("resp = %v, want approved with no reason", resp)
	}
	if resp.AccountId != s.AccountID.String() || resp.LedgerAccountId != s.LedgerAccountID.String() || resp.DecisionId == "" {
		t.Fatalf("resp = %v, want the spender's accounts and a decision id", resp)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "reserved" || open != 500 {
		t.Fatalf("reservation = %s with %d open, want reserved with 500", status, open)
	}
	if used := e.d.Used(s.ID); used != 500 {
		t.Fatalf("daily counter = %d, want 500", used)
	}
}

func TestAuthorize_DeclineOrder(t *testing.T) {
	past := policytest.Day
	for _, tc := range []struct {
		name   string
		opts   policytest.SpenderOpts
		unseen bool // the card is not in the read model
		edit   func(*policyv1.AuthorizeRequest)
		prior  int64 // already reserved today, for the daily-limit case
		reason commonv1.Reason
		rule   string
		index  int // position of the failing rule: results hold index+1 entries
	}{
		{"unknown card and EUR", policytest.SpenderOpts{}, true,
			func(r *policyv1.AuthorizeRequest) { r.Amount.Currency = "EUR" }, 0, commonv1.Reason_REASON_CARD_NOT_FOUND, "card_known", 0},
		{"frozen and expired", policytest.SpenderOpts{Status: "frozen", Expiry: "2511"}, false,
			func(r *policyv1.AuthorizeRequest) { r.Expiry = "2511" }, 0, commonv1.Reason_REASON_CARD_INACTIVE, "spender_active", 1},
		{"closing card", policytest.SpenderOpts{Status: "closing"}, false,
			nil, 0, commonv1.Reason_REASON_CARD_INACTIVE, "spender_active", 1},
		{"card expired and sub-account past its time", policytest.SpenderOpts{Kind: "subaccount", Expiry: "2511", ExpiresAt: &past}, false,
			func(r *policyv1.AuthorizeRequest) { r.Expiry = "2511" }, 0, commonv1.Reason_REASON_CARD_EXPIRED, "card_not_expired", 2},
		{"sub-account past its time and EUR", policytest.SpenderOpts{Kind: "subaccount", ExpiresAt: &past}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.Currency = "EUR" }, 0, commonv1.Reason_REASON_SPENDER_EXPIRED, "spender_not_expired", 3},
		{"EUR and blocked category", policytest.SpenderOpts{BlockedMccs: []string{"7995"}}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.Currency = "EUR"; r.Mcc = "7995" }, 0, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, "currency_usd", 4},
		{"empty currency", policytest.SpenderOpts{}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.Currency = "" }, 0, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, "currency_usd", 4},
		{"blocked category and merchant not listed", policytest.SpenderOpts{Kind: "subaccount", BlockedMccs: []string{"7995"}, AllowedMerchants: []string{"M1"}}, false,
			func(r *policyv1.AuthorizeRequest) { r.Mcc = "7995" }, 0, commonv1.Reason_REASON_MCC_BLOCKED, "category_allowed", 5},
		{"merchant not listed and over the per-transaction limit", policytest.SpenderOpts{Kind: "subaccount", AllowedMerchants: []string{"M1"}, PerTxn: 1000}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = 2000 }, 0, commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED, "merchant_allowed", 6},
		{"over the per-transaction and the daily limit", policytest.SpenderOpts{PerTxn: 1000, Daily: 1500}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = 2000 }, 0, commonv1.Reason_REASON_LIMIT_EXCEEDED, "per_transaction_limit", 7},
		{"over the daily limit only", policytest.SpenderOpts{PerTxn: 1000, Daily: 1500}, false,
			func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = 1000 }, 600, commonv1.Reason_REASON_LIMIT_EXCEEDED, "daily_limit", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			s := e.d.SeedSpenderWith(tc.opts)
			if tc.unseen {
				s.PanHMAC = []byte(strings.Repeat("x", 32))
			}
			if tc.prior > 0 {
				e.mustAuthorize(tap(s, "PRIOR", "000001", tc.prior))
			}
			req := tap(s, "L1", "000001", 500)
			if tc.edit != nil {
				tc.edit(req)
			}

			resp := e.mustAuthorize(req)

			if resp.Approved || resp.Reason != tc.reason {
				t.Fatalf("resp = %v, want a decline with %s", resp, tc.reason)
			}
			d := e.decision(resp.DecisionId)
			last := d.RuleResults[len(d.RuleResults)-1]
			if last.Rule != tc.rule || last.Passed || last.Reason != tc.reason || len(d.RuleResults) != tc.index+1 {
				t.Fatalf("rule results = %v, want %d entries ending with %s failed", d.RuleResults, tc.index+1, tc.rule)
			}
			for _, r := range d.RuleResults[:tc.index] {
				if !r.Passed {
					t.Fatalf("rule results = %v, only the last may fail", d.RuleResults)
				}
			}
		})
	}
}

func TestAuthorize_Decline_StoresDecisionAndReservesNothing(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{BlockedMccs: []string{"7995"}})
	blocked := tap(s, "L1", "000001", 500)
	blocked.Mcc = "7995"
	unknown := tap(policytest.Spender{PanHMAC: []byte(strings.Repeat("u", 32))}, "L2", "000001", 500)

	blockedResp, unknownResp := e.mustAuthorize(blocked), e.mustAuthorize(unknown)

	if e.rows("decisions") != 2 || e.rows("reservations") != 0 || e.rows("limit_usage") != 0 {
		t.Fatalf("decisions %d, reservations %d, counter rows %d; want 2, 0, 0", e.rows("decisions"), e.rows("reservations"), e.rows("limit_usage"))
	}
	if unknownResp.AccountId != "" || unknownResp.LedgerAccountId != "" {
		t.Fatalf("unknown card reply = %v, want no accounts", unknownResp)
	}
	if blockedResp.AccountId != s.AccountID.String() {
		t.Fatalf("a decline for a known card names its account, got %v", blockedResp)
	}
	if n := e.d.Count(`select count(*) from decisions where id = $1 and spender_id is null`, unknownResp.DecisionId); n != 1 {
		t.Fatalf("the decision for an unknown card must have a null spender_id")
	}
	if n := e.d.Count(`select count(*) from decisions where id = $1 and spender_id = $2`, blockedResp.DecisionId, s.ID); n != 1 {
		t.Fatalf("the decision for a known card must name its spender")
	}
}

func TestAuthorize_Duplicate(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	req := tap(s, "L1", "000001", 500)

	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.authorize(req)
		return resp.GetDecisionId() + fmt.Sprint(resp.GetApproved()), err
	})

	if e.rows("reservations") != 1 || e.rows("decisions") != 1 || e.d.Used(s.ID) != 500 {
		t.Fatalf("reservations %d, decisions %d, counter %d; want 1, 1, 500", e.rows("reservations"), e.rows("decisions"), e.d.Used(s.ID))
	}
}

func TestAuthorize_Concurrent(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	req := tap(s, "L1", "000001", 500)

	idempotencytest.Concurrent(t, 20, func() (string, error) {
		resp, err := e.authorize(req)
		return resp.GetDecisionId() + fmt.Sprint(resp.GetApproved()), err
	})

	if e.rows("reservations") != 1 || e.rows("decisions") != 1 || e.d.Used(s.ID) != 500 {
		t.Fatalf("reservations %d, decisions %d, counter %d; want 1, 1, 500", e.rows("reservations"), e.rows("decisions"), e.d.Used(s.ID))
	}
}

func TestAuthorize_Duplicate_Declined(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	req := tap(s, "L1", "000001", 500)
	req.Amount.Currency = "EUR"

	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.authorize(req)
		return resp.GetDecisionId() + fmt.Sprint(resp.GetReason()), err
	})

	if e.rows("decisions") != 1 || e.rows("reservations") != 0 {
		t.Fatalf("decisions %d, reservations %d; want 1, 0", e.rows("decisions"), e.rows("reservations"))
	}
}

func TestAuthorize_Concurrent_Declined(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	req := tap(s, "L1", "000001", 500)
	req.Amount.Currency = "EUR"

	idempotencytest.Concurrent(t, 20, func() (string, error) {
		resp, err := e.authorize(req)
		return resp.GetDecisionId() + fmt.Sprint(resp.GetReason()), err
	})

	if e.rows("decisions") != 1 || e.rows("reservations") != 0 || e.rows("limit_usage") != 0 {
		t.Fatalf("decisions %d, reservations %d, counter rows %d; want 1, 0, 0", e.rows("decisions"), e.rows("reservations"), e.rows("limit_usage"))
	}
}

// The 05 an Authorize gets on a tombstone is stored under its key (INV-5), so a repeat returns it even after the
// tombstone could no longer explain it.
func TestAuthorize_AfterTombstone_RepeatReturnsTheStoredReply(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	if _, err := e.release("L1", "000001"); err != nil {
		t.Fatal(err)
	}
	req := tap(s, "L1", "000001", 500)

	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := e.authorize(req)
		return resp.GetDecisionId() + fmt.Sprint(resp.GetApproved(), resp.GetReason(), resp.GetAccountId()), err
	})

	resp := e.mustAuthorize(req)
	if resp.Approved || resp.Reason != commonv1.Reason_REASON_LIFECYCLE_REVERSED || resp.AccountId != s.AccountID.String() {
		t.Fatalf("repeat = %v; want the stored LIFECYCLE_REVERSED decline naming the card's account", resp)
	}
	if e.rows("decisions") != 1 || e.rows("reservations") != 1 || e.d.Used(s.ID) != 0 {
		t.Fatalf("decisions %d, reservations %d, counter %d; want 1, the tombstone alone, 0", e.rows("decisions"), e.rows("reservations"), e.d.Used(s.ID))
	}
}

func TestAuthorize_DuplicateAfterFreeze_ReturnsStoredApproval(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	first := e.mustAuthorize(tap(s, "L1", "000001", 500))
	e.d.SetStatus(s.ID, "frozen")

	again := e.mustAuthorize(tap(s, "L1", "000001", 500))

	if !again.Approved || again.DecisionId != first.DecisionId {
		t.Fatalf("repeat after a freeze = %v, want the stored approval %v", again, first)
	}
	if e.rows("reservations") != 1 || e.d.Used(s.ID) != 500 {
		t.Fatalf("reservations %d, counter %d; want 1, 500", e.rows("reservations"), e.d.Used(s.ID))
	}
	if fresh := e.mustAuthorize(tap(s, "L2", "000001", 500)); fresh.Approved || fresh.Reason != commonv1.Reason_REASON_CARD_INACTIVE {
		t.Fatalf("a new message on the frozen card = %v, want a decline 62", fresh)
	}
}

func TestAuthorize_DuplicateAfterRelease_DoesNotReserveAgain(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	first := e.mustAuthorize(tap(s, "L1", "000001", 500))
	if _, err := e.release("L1", "000001"); err != nil {
		t.Fatal(err)
	}

	again := e.mustAuthorize(tap(s, "L1", "000001", 500))

	if !again.Approved || again.DecisionId != first.DecisionId {
		t.Fatalf("repeat after a release = %v, want the stored approval %v", again, first)
	}
	if status, open := e.d.Reservation("L1", "000001"); status != "released" || open != 0 || e.d.Used(s.ID) != 0 {
		t.Fatalf("reservation %s with %d open, counter %d; want released, 0, 0", status, open, e.d.Used(s.ID))
	}
}

func TestAuthorize_DuplicateWithAnotherPayload_ReturnsTheStoredDecision(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	first := e.mustAuthorize(tap(s, "L1", "000001", 500))

	again := e.mustAuthorize(tap(s, "L1", "000001", 900))

	if again.DecisionId != first.DecisionId || e.d.Used(s.ID) != 500 {
		t.Fatalf("again = %v, counter %d; v1 does not compare payloads, so the stored decision stands", again, e.d.Used(s.ID))
	}
}

func TestAuthorize_Increment_ReservesItsOwnAmount(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})

	base := e.mustAuthorize(tap(s, "L1", "000001", 500))
	inc := e.mustAuthorize(tap(s, "L1", "000002", 200))

	if !base.Approved || !inc.Approved || base.DecisionId == inc.DecisionId {
		t.Fatalf("base %v, increment %v; want two approvals with their own decisions", base, inc)
	}
	if e.d.Used(s.ID) != 700 || e.rows("reservations") != 2 {
		t.Fatalf("counter %d, reservations %d; want 700, 2", e.d.Used(s.ID), e.rows("reservations"))
	}
	if _, open := e.d.Reservation("L1", "000002"); open != 200 {
		t.Fatalf("the increment's reservation has %d open, want 200", open)
	}
}

func TestAuthorize_DailyLimit_ConcurrentCannotExceed(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1000})
	var approved atomic.Int64

	fns := make([]func() error, 20)
	for i := range fns {
		fns[i] = func() error {
			resp, err := e.authorize(tap(s, fmt.Sprintf("L%02d", i), "000001", 100))
			if resp.GetApproved() {
				approved.Add(1)
			}
			return err
		}
	}
	for i, err := range together(fns...) {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}

	if approved.Load() != 10 || e.d.Used(s.ID) != 1000 || e.rows("reservations") != 10 || e.rows("decisions") != 20 {
		t.Fatalf("approved %d, counter %d, reservations %d, decisions %d; want 10, 1000, 10, 20",
			approved.Load(), e.d.Used(s.ID), e.rows("reservations"), e.rows("decisions"))
	}
}

func TestAuthorize_DailyLimit_ExactlyAtLimitApproves(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1000})

	a, b := e.mustAuthorize(tap(s, "L1", "000001", 600)), e.mustAuthorize(tap(s, "L2", "000001", 400))
	over := e.mustAuthorize(tap(s, "L3", "000001", 1))

	if !a.Approved || !b.Approved || e.d.Used(s.ID) != 1000 {
		t.Fatalf("a %v, b %v, counter %d; want both approved and 1000 used", a, b, e.d.Used(s.ID))
	}
	if over.Approved || over.Reason != commonv1.Reason_REASON_LIMIT_EXCEEDED || e.d.Used(s.ID) != 1000 {
		t.Fatalf("over = %v, counter %d; want a decline 61 and the counter untouched", over, e.d.Used(s.ID))
	}
}

func TestAuthorize_DailyLimit_FirstTapOverLimitInsertsNothing(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 5000, Daily: 1000})

	resp := e.mustAuthorize(tap(s, "L1", "000001", 2000))

	if resp.Approved || resp.Reason != commonv1.Reason_REASON_LIMIT_EXCEEDED {
		t.Fatalf("resp = %v, want a decline 61", resp)
	}
	if e.rows("limit_usage") != 0 || e.rows("reservations") != 0 {
		t.Fatalf("counter rows %d, reservations %d; a first tap that cannot fit must write neither", e.rows("limit_usage"), e.rows("reservations"))
	}
	if last := e.decision(resp.DecisionId).RuleResults; last[len(last)-1].Rule != "daily_limit" {
		t.Fatalf("rule results = %v, want daily_limit to be the failing rule", last)
	}
}

func TestAuthorize_DailyLimit_NewUTCDayStartsFresh(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1000})
	e.mustAuthorize(tap(s, "L1", "000001", 1000))
	if full := e.mustAuthorize(tap(s, "L2", "000001", 100)); full.Approved {
		t.Fatalf("the day is full, got %v", full)
	}

	e.clock.Set(time.Date(2026, 12, 5, 23, 59, 59, 0, time.UTC))
	if late := e.mustAuthorize(tap(s, "L3", "000001", 100)); late.Approved {
		t.Fatalf("the last second of the day is still the same day, got %v", late)
	}
	next := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	e.clock.Set(next)
	if fresh := e.mustAuthorize(tap(s, "L4", "000001", 100)); !fresh.Approved {
		t.Fatalf("a new UTC day starts at zero, got %v", fresh)
	}

	if e.d.UsedOn(s.ID, next) != 100 || e.d.Used(s.ID) != 1000 {
		t.Fatalf("counters: new day %d, old day %d; want 100 and 1000", e.d.UsedOn(s.ID, next), e.d.Used(s.ID))
	}
}

func TestAuthorize_SubaccountExpired(t *testing.T) {
	e := newEnv(t)
	expires := e.clock.Now()
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{Kind: "subaccount", ExpiresAt: &expires})

	resp := e.mustAuthorize(tap(s, "L1", "000001", 500))

	if resp.Approved || resp.Reason != commonv1.Reason_REASON_SPENDER_EXPIRED {
		t.Fatalf("resp = %v, want a decline 54 (spender expired) at the expiry instant", resp)
	}
	if e.rows("reservations") != 0 {
		t.Fatal("an expired sub-account must reserve nothing")
	}
}

func TestAuthorize_SubaccountMerchantNotAllowed(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{Kind: "subaccount", AllowedMerchants: []string{"MERCHANT0000001"}})
	other := tap(s, "L1", "000001", 500)
	other.MerchantId = "MERCHANT0000002"
	padded := tap(s, "L2", "000001", 500)
	padded.MerchantId = "MERCHANT0000001   "
	empty := tap(s, "L3", "000001", 500)
	empty.MerchantId = ""

	if r := e.mustAuthorize(other); r.Approved || r.Reason != commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED {
		t.Fatalf("a merchant off the list = %v, want a decline 57", r)
	}
	if r := e.mustAuthorize(empty); r.Approved || r.Reason != commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED {
		t.Fatalf("an empty merchant against a list = %v, want a decline 57", r)
	}
	if r := e.mustAuthorize(padded); !r.Approved {
		t.Fatalf("DE42 is compared trimmed, got %v", r)
	}
}

func TestAuthorize_SubaccountUsesItsLedgerAccount(t *testing.T) {
	e := newEnv(t)
	sub := e.d.SeedSpenderWith(policytest.SpenderOpts{Kind: "subaccount"})

	resp := e.mustAuthorize(tap(sub, "L1", "000001", 500))

	if !resp.Approved || resp.LedgerAccountId != sub.LedgerAccountID.String() || resp.AccountId != sub.AccountID.String() {
		t.Fatalf("resp = %v, want the sub-account's own ledger account %s", resp, sub.LedgerAccountID)
	}
}

func TestAuthorize_InvalidRequest(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	for _, tc := range []struct {
		name string
		edit func(*policyv1.AuthorizeRequest)
	}{
		{"pan_hmac too short", func(r *policyv1.AuthorizeRequest) { r.PanHmac = r.PanHmac[:31] }},
		{"pan_hmac too long", func(r *policyv1.AuthorizeRequest) { r.PanHmac = append(r.PanHmac, 0) }},
		{"no amount", func(r *policyv1.AuthorizeRequest) { r.Amount = nil }},
		{"zero amount", func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = 0 }},
		{"negative amount", func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = -1 }},
		{"amount above DE4", func(r *policyv1.AuthorizeRequest) { r.Amount.AmountMinor = 1_000_000_000_000 }},
		{"stan too short", func(r *policyv1.AuthorizeRequest) { r.Stan = "00001" }},
		{"stan not digits", func(r *policyv1.AuthorizeRequest) { r.Stan = "00000a" }},
		{"empty stan", func(r *policyv1.AuthorizeRequest) { r.Stan = "" }},
		{"mcc too short", func(r *policyv1.AuthorizeRequest) { r.Mcc = "541" }},
		{"mcc not digits", func(r *policyv1.AuthorizeRequest) { r.Mcc = "54a1" }},
		{"expiry too short", func(r *policyv1.AuthorizeRequest) { r.Expiry = "291" }},
		{"expiry month 00", func(r *policyv1.AuthorizeRequest) { r.Expiry = "2900" }},
		{"expiry month 13", func(r *policyv1.AuthorizeRequest) { r.Expiry = "2913" }},
		{"empty lifecycle", func(r *policyv1.AuthorizeRequest) { r.LifecycleId = "" }},
		{"lifecycle over 64 bytes", func(r *policyv1.AuthorizeRequest) { r.LifecycleId = strings.Repeat("L", 65) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tap(s, "L1", "000001", 500)
			tc.edit(req)
			_, err := e.authorize(req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
		})
	}
	for _, table := range []string{"decisions", "reservations", "limit_usage"} {
		if n := e.rows(table); n != 0 {
			t.Fatalf("%s has %d rows after invalid requests, want none", table, n)
		}
	}
}

func TestAuthorize_AcceptsTheLargestAmountAndLifecycle(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{})
	req := tap(s, strings.Repeat("L", 64), "000001", 999_999_999_999)

	resp, err := e.authorize(req)

	if err != nil || resp.Approved || resp.Reason != commonv1.Reason_REASON_LIMIT_EXCEEDED {
		t.Fatalf("resp = %v, err = %v; the boundary values are valid, so this is a decline 61", resp, err)
	}
}

func TestAuthorize_ConcurrentWithReleaseAndEvents_NoDeadlock(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1_000_000})
	const lifecycles = 30

	fns := make([]func() error, lifecycles)
	for i := range fns {
		lifecycle := fmt.Sprintf("L%02d", i)
		fns[i] = func() error {
			for stan, amount := range map[string]int64{"000001": 100, "000002": 50} {
				if _, err := e.authorize(tap(s, lifecycle, stan, amount)); err != nil {
					return fmt.Errorf("authorize %s/%s: %w", lifecycle, stan, err)
				}
			}
			switch i % 3 {
			case 0: // stays open
				return nil
			case 1: // the direct release against the event that frees the same lifecycle
				errs := together(
					func() error { _, err := e.release(lifecycle, "000001"); return err },
					func() error { return e.events.Handle(ctxT(t), releaseEvent(t, lifecycle, 150)) },
					func() error { _, err := e.authorize(tap(s, lifecycle, "000002", 50)); return err },
				)
				return firstError(errs)
			default:
				return e.events.Handle(ctxT(t), releaseEvent(t, lifecycle, 150))
			}
		}
	}
	for i, err := range together(fns...) {
		if err != nil {
			t.Fatalf("lifecycle %d: %v", i, err)
		}
	}

	var openSum int64
	if err := e.d.Owner.QueryRow(ctxT(t), `select coalesce(sum(open_minor), 0) from reservations where status = 'reserved'`).Scan(&openSum); err != nil {
		t.Fatal(err)
	}
	if used := e.d.Used(s.ID); used != openSum || used != 10*150 {
		t.Fatalf("counter %d, open reservations %d; want both 1500 (the ten lifecycles left open)", used, openSum)
	}
}

// A same-card burst queues on the spender's limit_usage row, so the statement that takes it is the last one before the
// commit, on an approval and on a limit decline alike: the row is held for the commit alone.
func TestAuthorize_LimitUpsertIsTheLastStatementBeforeCommit(t *testing.T) {
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: 1000, Daily: 1000})
	var log pgtest.Statements
	p := service.New(e.d.TracedAppPool(2, &log), e.clock)

	for _, tc := range []struct {
		lifecycle string
		amount    int64
		approved  bool
	}{{"L1", 600, true}, {"L2", 600, false}} {
		resp, err := p.Authorize(ctxT(t), tap(s, tc.lifecycle, "000001", tc.amount))
		if err != nil || resp.Approved != tc.approved {
			t.Fatalf("%s: resp %v, err %v; want approved=%v", tc.lifecycle, resp, err, tc.approved)
		}
		if last := pgtest.BeforeCommit(log.Take()); !strings.HasPrefix(last, "-- name: ReserveDailyAndDecide ") {
			t.Errorf("%s (approved=%v): the statement before the commit is %q, want the limit_usage upsert", tc.lifecycle, tc.approved, last)
		}
	}
}

// Twenty taps of uneven amounts race for one spender's daily limit (INV-4 for the limit): the counter never passes the
// limit, it equals the approved amounts and their open reservations, and every decline is a limit decline that
// really did not fit.
func TestAuthorize_SameSpenderBurst_NeverOverReservesDailyLimit(t *testing.T) {
	const daily, taps = 1000, 20
	e := newEnv(t)
	s := e.d.SeedSpenderWith(policytest.SpenderOpts{PerTxn: daily, Daily: daily})
	resps := make([]*policyv1.AuthorizeResponse, taps)
	amount := func(i int) int64 { return int64(70 + 37*(i%7)) }

	fns := make([]func() error, taps)
	for i := range fns {
		fns[i] = func() error {
			var err error
			resps[i], err = e.authorize(tap(s, fmt.Sprintf("L%02d", i), "000001", amount(i)))
			return err
		}
	}
	for i, err := range together(fns...) {
		if err != nil {
			t.Fatalf("tap %d: %v", i, err)
		}
	}

	var approvedSum int64
	approved := 0
	for i, r := range resps {
		if r.Approved {
			approved++
			approvedSum += amount(i)
		}
	}
	used := e.d.Used(s.ID)
	if used != approvedSum || used > daily || e.rows("reservations") != approved || e.rows("decisions") != taps {
		t.Fatalf("counter %d, approved sum %d (limit %d), reservations %d, approvals %d, decisions %d",
			used, approvedSum, daily, e.rows("reservations"), approved, e.rows("decisions"))
	}
	for i, r := range resps {
		if r.Approved {
			continue
		}
		// The counter only grows during the burst, so a tap that fitted at its turn still fits at the end.
		if r.Reason != commonv1.Reason_REASON_LIMIT_EXCEEDED || amount(i) <= daily-used {
			t.Errorf("tap %d of %d declined %s with %d of the limit left at the end", i, amount(i), r.Reason, daily-used)
		}
		if rules := e.decision(r.DecisionId).RuleResults; rules[len(rules)-1].Rule != "daily_limit" {
			t.Errorf("tap %d: rule results %v, want daily_limit to be the failing rule", i, rules)
		}
	}
}

func firstError(errs []error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
