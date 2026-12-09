package service

import (
	"slices"
	"strings"
	"time"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// Rule names as stored in a decision's rule_results.
const (
	ruleCardKnown         = "card_known"
	ruleSpenderActive     = "spender_active"
	ruleCardNotExpired    = "card_not_expired"
	ruleSpenderNotExpired = "spender_not_expired"
	ruleCurrencyUSD       = "currency_usd"
	ruleCategoryAllowed   = "category_allowed"
	ruleMerchantAllowed   = "merchant_allowed"
	rulePerTransaction    = "per_transaction_limit"
	ruleDailyLimit        = "daily_limit"
	// ruleNotReleased fails alone when a Release overtook this Authorize; the rules evaluated before the claim are dropped.
	ruleNotReleased = "not_released"
)

// input is a validated Authorize request.
type input struct {
	panHMAC     []byte
	amount      int64
	currency    string
	mcc         string
	expiry      string
	merchantID  string
	lifecycleID string
	stan        string
}

type ruleResult struct {
	rule   string
	passed bool
	reason commonv1.Reason
}

type check struct {
	rule   string
	reason commonv1.Reason
	pass   func(in input, s *db.Spender, now time.Time) bool
}

// checks are rules 1 to 8 in the order that decides which reason a tap with several faults gets. Each after the first
// runs only when the card is known, so s is never nil there. Rule 9, the daily limit, writes and lives in Authorize.
var checks = []check{
	{ruleCardKnown, commonv1.Reason_REASON_CARD_NOT_FOUND, func(_ input, s *db.Spender, _ time.Time) bool { return s != nil }},
	{ruleSpenderActive, commonv1.Reason_REASON_CARD_INACTIVE, func(_ input, s *db.Spender, _ time.Time) bool { return s.Status == "active" }},
	{ruleCardNotExpired, commonv1.Reason_REASON_CARD_EXPIRED, func(in input, s *db.Spender, now time.Time) bool {
		return s.Expiry != nil && in.expiry == *s.Expiry && now.Before(endOfExpiryMonth(in.expiry))
	}},
	{ruleSpenderNotExpired, commonv1.Reason_REASON_SPENDER_EXPIRED, func(_ input, s *db.Spender, now time.Time) bool {
		return s.ExpiresAt == nil || now.Before(*s.ExpiresAt)
	}},
	{ruleCurrencyUSD, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, func(in input, _ *db.Spender, _ time.Time) bool { return in.currency == "USD" }},
	{ruleCategoryAllowed, commonv1.Reason_REASON_MCC_BLOCKED, func(in input, s *db.Spender, _ time.Time) bool {
		return !slices.Contains(s.BlockedMccs, in.mcc)
	}},
	{ruleMerchantAllowed, commonv1.Reason_REASON_MERCHANT_NOT_ALLOWED, func(in input, s *db.Spender, _ time.Time) bool {
		id := strings.TrimSpace(in.merchantID)
		return len(s.AllowedMerchants) == 0 || id != "" && slices.Contains(s.AllowedMerchants, id)
	}},
	{rulePerTransaction, commonv1.Reason_REASON_LIMIT_EXCEEDED, func(in input, s *db.Spender, _ time.Time) bool {
		return in.amount <= s.PerTxnLimitMinor
	}},
}

// evaluate runs rules 1 to 8 on s (nil when the card is unknown) and returns each result up to and including the first
// failure; rules not reached are left out.
func evaluate(in input, s *db.Spender, now time.Time) []ruleResult {
	results := make([]ruleResult, 0, len(checks)+1)
	for _, c := range checks {
		ok := c.pass(in, s, now)
		r := ruleResult{rule: c.rule, passed: ok}
		if !ok {
			r.reason = c.reason
		}
		results = append(results, r)
		if !ok {
			break
		}
	}
	return results
}

// endOfExpiryMonth is the first instant after a YYMM expiry: a card is valid through the end of its last month, UTC.
// expiry is already validated as four digits with a month of 01 to 12.
func endOfExpiryMonth(expiry string) time.Time {
	year := 2000 + int(expiry[0]-'0')*10 + int(expiry[1]-'0')
	month := int(expiry[2]-'0')*10 + int(expiry[3]-'0')
	return time.Date(year, time.Month(month+1), 1, 0, 0, 0, 0, time.UTC)
}
