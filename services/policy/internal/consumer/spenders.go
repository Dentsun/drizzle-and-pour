package consumer

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/db"
)

// insertCard creates the spender of a new card. A second card.created for the same card changes nothing.
func insertCard(ctx context.Context, q *db.Queries, c *eventsv1.CardState) error {
	p, err := cardParams(c)
	if err != nil {
		return err
	}
	return q.InsertCardSpender(ctx, db.InsertCardSpenderParams(p))
}

// upsertCard applies a card.updated. It has no version: events of one card share a Kafka partition, so they arrive in
// order, and an update that finds no spender creates it, because the event is complete.
func upsertCard(ctx context.Context, q *db.Queries, c *eventsv1.CardState) error {
	p, err := cardParams(c)
	if err != nil {
		return err
	}
	return q.UpsertCardSpender(ctx, db.UpsertCardSpenderParams(p))
}

func cardParams(c *eventsv1.CardState) (db.InsertCardSpenderParams, error) {
	ids, err := parseIDs(c.GetCardId(), c.GetAccountId(), c.GetLedgerAccountId())
	if err != nil {
		return db.InsertCardSpenderParams{}, kafka.Permanent(fmt.Errorf("card %q: %w", c.GetCardId(), err))
	}
	return db.InsertCardSpenderParams{
		SourceID: ids[0], AccountID: ids[1], LedgerAccountID: ids[2], PanHmac: c.GetPanHmac(), Expiry: c.GetExpiry(),
		Status: c.GetStatus(), PerTxnLimitMinor: c.GetPerTxnLimitMinor(), DailyLimitMinor: c.GetDailyLimitMinor(), BlockedMccs: orEmpty(c.GetBlockedMccs()),
	}, nil
}

// upsertAgent applies an agent.created or agent.updated; one older than the stored version is ignored.
func upsertAgent(ctx context.Context, q *db.Queries, a *eventsv1.AgentState) error {
	// An agent that never activated has no ledger account and policy never saw it: there is no row to close.
	if a.GetLedgerAccountId() == "" && a.GetStatus() == "closed" {
		return nil
	}
	ids, err := parseIDs(a.GetAgentId(), a.GetAccountId(), a.GetLedgerAccountId())
	if err != nil {
		return kafka.Permanent(fmt.Errorf("agent %q: %w", a.GetAgentId(), err))
	}
	var expires *time.Time
	if a.GetExpiresAt() != nil {
		t := a.GetExpiresAt().AsTime()
		expires = &t
	}
	err = q.UpsertAgentSpender(ctx, db.UpsertAgentSpenderParams{
		SourceID: ids[0], AccountID: ids[1], LedgerAccountID: ids[2], PanHmac: a.GetCardPanHmac(), Expiry: a.GetCardExpiry(),
		Status: a.GetStatus(), PerTxnLimitMinor: a.GetPerTxnLimitMinor(), DailyLimitMinor: a.GetDailyLimitMinor(),
		BlockedMccs: orEmpty(a.GetBlockedMccs()), AllowedMerchants: orEmpty(a.GetAllowedMerchants()), ExpiresAt: expires, Version: a.GetVersion(),
	})
	return err
}

func parseIDs(raw ...string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, len(raw))
	for i, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("id %q: %w", s, err)
		}
		out[i] = id
	}
	return out, nil
}

// orEmpty gives pgx an empty array rather than NULL for a column that is not null.
func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
