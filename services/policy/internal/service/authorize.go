package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// Authorize decides one authorization message and, on approval, reserves its amount against the spender's UTC-day limit.
//
// The spender is read and the rules before the daily limit are evaluated before the transaction: the read model is
// eventually consistent by design, so the spender is a plain read either way. Then one READ COMMITTED transaction
// claims the key and writes. The advisory lock on (lifecycle, stan) is the idempotency claim: a concurrent duplicate
// waits there and then reads the committed decision, so its own evaluation is thrown away. A tombstone under the key
// (a Release got there first) stores a LIFECYCLE_REVERSED decline and reserves nothing (ADR 0116). The last statement takes
// the daily limit, inserts the reservation and stores the decision at once, so the spender's limit_usage row is held
// for the commit alone. The limit is taken before the new reservation row is inserted and no existing reservation row
// is ever locked after it, because Release and the event route lock a reservation first and the limit counter second
// (ADR 0045).
func (p *Policy) Authorize(ctx context.Context, req *policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
	in, err := validateAuthorize(req)
	if err != nil {
		return nil, err
	}
	var spender *db.Spender
	switch s, err := db.New(p.pool).GetSpenderByHmac(ctx, in.panHMAC); {
	case err == nil:
		spender = &s
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, failed("authorize", err)
	}
	now := p.clock.Now()
	results := evaluate(in, spender, now)

	var resp *policyv1.AuthorizeResponse
	err = p.inTx(ctx, "authorize", func(q *db.Queries) error {
		var err error
		resp, err = authorize(ctx, q, in, spender, results, now.UTC().Truncate(24*time.Hour))
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func authorize(ctx context.Context, q *db.Queries, in input, spender *db.Spender, results []ruleResult, day time.Time) (*policyv1.AuthorizeResponse, error) {
	if err := q.LockDecisionKey(ctx, db.LockDecisionKeyParams{LifecycleID: in.lifecycleID, Stan: in.stan}); err != nil {
		return nil, err
	}
	stored, err := q.GetDecisionByKey(ctx, db.GetDecisionByKeyParams{LifecycleID: in.lifecycleID, Stan: in.stan})
	if err == nil {
		return storedReply(db.GetDecisionRow(stored))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	switch released, err := q.TombstoneExists(ctx, db.TombstoneExistsParams{LifecycleID: in.lifecycleID, Stan: in.stan}); {
	case err != nil:
		return nil, err
	case released:
		return record(ctx, q, in, spender, []ruleResult{{rule: ruleNotReleased, reason: commonv1.Reason_REASON_LIFECYCLE_REVERSED}})
	}
	if !results[len(results)-1].passed {
		return record(ctx, q, in, spender, results)
	}
	return reserveDaily(ctx, q, in, spender, results, day)
}

// record stores the decision the rule results add up to and returns it as the reply.
func record(ctx context.Context, q *db.Queries, in input, spender *db.Spender, results []ruleResult) (*policyv1.AuthorizeResponse, error) {
	raw, err := ruleJSON(results)
	if err != nil {
		return nil, err
	}
	last := results[len(results)-1]
	params := db.InsertDecisionParams{LifecycleID: in.lifecycleID, Stan: in.stan, Approved: last.passed, Reason: last.reason.String(), RuleResults: raw}
	if spender != nil {
		params.SpenderID = &spender.ID
	}
	row, err := q.InsertDecision(ctx, params)
	if err != nil {
		return nil, err
	}
	return reply(last, spender, row.ID.String()), nil
}

// reserveDaily applies the daily limit to results, which all passed, and stores the decision either way.
func reserveDaily(ctx context.Context, q *db.Queries, in input, spender *db.Spender, results []ruleResult, day time.Time) (*policyv1.AuthorizeResponse, error) {
	fits := slices.Concat(results, []ruleResult{{rule: ruleDailyLimit, passed: true}})
	over := slices.Concat(results, []ruleResult{{rule: ruleDailyLimit, reason: commonv1.Reason_REASON_LIMIT_EXCEEDED}})
	fitsJSON, err := ruleJSON(fits)
	if err != nil {
		return nil, err
	}
	overJSON, err := ruleJSON(over)
	if err != nil {
		return nil, err
	}
	row, err := q.ReserveDailyAndDecide(ctx, db.ReserveDailyAndDecideParams{
		LifecycleID: in.lifecycleID, Stan: in.stan, SpenderID: spender.ID, UsageDate: day, Amount: in.amount, DailyLimit: spender.DailyLimitMinor,
		ApprovedReason: fits[len(fits)-1].reason.String(), ApprovedRules: fitsJSON,
		DeclinedReason: over[len(over)-1].reason.String(), DeclinedRules: overJSON,
	})
	if err != nil {
		return nil, err
	}
	last := over[len(over)-1]
	if row.Approved {
		last = fits[len(fits)-1]
	}
	return reply(last, spender, row.ID.String()), nil
}

func ruleJSON(results []ruleResult) ([]byte, error) {
	stored := make([]storedRule, len(results))
	for i, r := range results {
		stored[i] = storedRule{Rule: r.rule, Passed: r.passed, Reason: r.reason.String()}
	}
	return json.Marshal(stored)
}

// reply is the answer to a new decision; a known card's reply names its accounts even on a decline.
func reply(last ruleResult, spender *db.Spender, decisionID string) *policyv1.AuthorizeResponse {
	resp := &policyv1.AuthorizeResponse{Approved: last.passed, Reason: last.reason, DecisionId: decisionID}
	if spender != nil {
		resp.AccountId, resp.LedgerAccountId = spender.AccountID.String(), spender.LedgerAccountID.String()
	}
	return resp
}

// storedRule is one entry of decisions.rule_results; it never carries the card hash.
type storedRule struct {
	Rule   string `json:"rule"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
}

func storedReply(d db.GetDecisionRow) (*policyv1.AuthorizeResponse, error) {
	reason, err := parseReason(d.Reason)
	if err != nil {
		return nil, err
	}
	resp := &policyv1.AuthorizeResponse{Approved: d.Approved, Reason: reason, DecisionId: d.ID.String()}
	if d.AccountID != nil && d.LedgerAccountID != nil {
		resp.AccountId, resp.LedgerAccountId = d.AccountID.String(), d.LedgerAccountID.String()
	}
	return resp, nil
}

// parseReason reads back a stored Reason name; a name this build does not know is a bug, not a client error.
func parseReason(name string) (commonv1.Reason, error) {
	v, ok := commonv1.Reason_value[name]
	if !ok {
		return 0, fmt.Errorf("stored reason %q is not a known Reason", name)
	}
	return commonv1.Reason(v), nil
}

const maxAmountMinor = 999_999_999_999 // the ISO 8583 DE4 ceiling

func validateAuthorize(req *policyv1.AuthorizeRequest) (input, error) {
	amount := req.GetAmount().GetAmountMinor()
	switch {
	case len(req.GetPanHmac()) != 32:
		return input{}, invalid("pan_hmac must be 32 bytes")
	case amount < 1 || amount > maxAmountMinor:
		return input{}, invalid("amount.amount_minor must be 1 to 999999999999")
	case !digits(req.GetMcc(), 4):
		return input{}, invalid("mcc must be four digits")
	case !digits(req.GetExpiry(), 4) || req.GetExpiry()[2:] < "01" || req.GetExpiry()[2:] > "12":
		return input{}, invalid("expiry must be YYMM with a month of 01 to 12")
	}
	if err := validateKey(req.GetLifecycleId(), req.GetStan()); err != nil {
		return input{}, err
	}
	return input{
		panHMAC: req.GetPanHmac(), amount: amount, currency: req.GetAmount().GetCurrency(), mcc: req.GetMcc(), expiry: req.GetExpiry(),
		merchantID: req.GetMerchantId(), lifecycleID: req.GetLifecycleId(), stan: req.GetStan(),
	}, nil
}

// validateKey checks the (lifecycle_id, stan) pair that names a reservation.
func validateKey(lifecycleID, stan string) error {
	switch {
	case lifecycleID == "" || len(lifecycleID) > 64:
		return invalid("lifecycle_id must be 1 to 64 bytes")
	case !digits(stan, 6):
		return invalid("stan must be six digits")
	}
	return nil
}

func digits(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
