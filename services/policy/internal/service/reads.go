package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// GetDecision returns the stored decision with the result of every rule evaluated.
func (p *Policy) GetDecision(ctx context.Context, req *policyv1.GetDecisionRequest) (*policyv1.GetDecisionResponse, error) {
	id, err := uuid.Parse(req.GetDecisionId())
	if err != nil {
		return nil, invalid("decision_id must be a UUID")
	}
	row, err := db.New(p.pool).GetDecision(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no such decision")
	}
	if err != nil {
		return nil, failed("get decision", err)
	}
	d, err := decisionOf(row)
	if err != nil {
		return nil, failed("get decision", err)
	}
	return &policyv1.GetDecisionResponse{Decision: d}, nil
}

func decisionOf(row db.GetDecisionRow) (*policyv1.Decision, error) {
	reason, err := parseReason(row.Reason)
	if err != nil {
		return nil, err
	}
	var stored []storedRule
	if err := json.Unmarshal(row.RuleResults, &stored); err != nil {
		return nil, fmt.Errorf("decision %s rule_results: %w", row.ID, err)
	}
	d := &policyv1.Decision{
		DecisionId: row.ID.String(), LifecycleId: row.LifecycleID, Stan: row.Stan, Approved: row.Approved, Reason: reason,
		CreatedAt: timestamppb.New(row.CreatedAt),
	}
	for _, r := range stored {
		rr, err := parseReason(r.Reason)
		if err != nil {
			return nil, err
		}
		d.RuleResults = append(d.RuleResults, &policyv1.RuleResult{Rule: r.Rule, Passed: r.Passed, Reason: rr})
	}
	return d, nil
}

// ResolveCard maps a card HMAC to its accounts whatever the spender's status: a closed sub-account keeps its hash, so a late
// clearing still finds its card.
func (p *Policy) ResolveCard(ctx context.Context, req *policyv1.ResolveCardRequest) (*policyv1.ResolveCardResponse, error) {
	if len(req.GetPanHmac()) != 32 {
		return nil, invalid("pan_hmac must be 32 bytes")
	}
	s, err := db.New(p.pool).GetSpenderByHmac(ctx, req.GetPanHmac())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusal(codes.NotFound, commonv1.Reason_REASON_CARD_NOT_FOUND, "no such card")
	}
	if err != nil {
		return nil, failed("resolve card", err)
	}
	return &policyv1.ResolveCardResponse{AccountId: s.AccountID.String(), LedgerAccountId: s.LedgerAccountID.String()}, nil
}
