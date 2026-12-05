package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// closingBatch bounds how many closing agents one pass looks at.
const closingBatch = 100

// RunClosing runs CloseAgents every interval until ctx ends (ADR 0043).
func (s *Server) RunClosing(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := s.CloseAgents(ctx); err != nil {
				slog.Error("closing job failed", "err", err)
			} else if n > 0 {
				slog.Info("agents closed", "count", n)
			}
		}
	}
}

// CloseAgents finishes the closing of every agent that is ready and returns how many it closed. An agent is ready
// when its sub-account has no active hold and a balance that is not negative; one that is not stays closing and is
// looked at again on the next pass. Any number of replicas may run it: a row another replica holds is skipped.
func (s *Server) CloseAgents(ctx context.Context) (int, error) {
	ids, err := db.New(s.pool).ListClosingAgentIDs(ctx, closingBatch)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, id := range ids {
		done, err := s.closeAgent(ctx, id)
		if err != nil {
			slog.Error("closing agent failed", "agent_id", id, "err", err)
			continue
		}
		if done {
			closed++
		}
	}
	return closed, nil
}

// closeAgent closes one agent in one transaction: it returns the sub-account's whole balance to the main account,
// closes the card, marks the agent closed and writes agent.updated. A crash after the ledger posting is safe: the
// posting is keyed return:<agent>:close, and the next pass finds the balance already zero.
func (s *Server) closeAgent(ctx context.Context, id uuid.UUID) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	agent, err := q.LockClosingAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if agent.LedgerAccountID != nil {
		ready, err := s.returnBalance(ctx, agent)
		if err != nil || !ready {
			return false, err
		}
	}
	if err := q.CloseCardOfAgent(ctx, &agent.ID); err != nil {
		return false, err
	}
	closed, err := q.FinishClosingAgent(ctx, agent.ID)
	if err != nil {
		return false, err
	}
	if err := s.publish(ctx, tx, aggregateAgent, closed.AccountID.String(), "agent.updated", &eventsv1.AgentUpdated{Agent: agentState(closed, nil)}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// returnBalance moves what is left on the agent's sub-account back to the main account. It reports false, with no
// error, when the agent cannot close yet: a hold is active, the balance is negative (the owner must top it up), or the
// ledger refused for lack of available funds because a hold landed meanwhile.
func (s *Server) returnBalance(ctx context.Context, agent db.Agent) (bool, error) {
	ledgerCtx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	holds, err := s.ledger.ListHolds(ledgerCtx, &ledgerv1.ListHoldsRequest{
		AccountId: agent.LedgerAccountID.String(), Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, Limit: 1,
	})
	if err != nil || len(holds.GetHolds()) > 0 {
		return false, err
	}
	resp, err := s.ledger.GetBalance(ledgerCtx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: agent.LedgerAccountID.String()}})
	if err != nil {
		return false, err
	}
	posted := resp.GetBalance().GetPostedMinor()
	if posted < 0 {
		return false, nil
	}
	if posted == 0 {
		return true, nil
	}
	err = s.moveBetween(ctx, "agent_return", "return:"+agent.ID.String()+":close", agentLedgerCode(agent.AccountID, agent.ID), ledgerCode(agent.AccountID), posted,
		map[string]any{"agent_id": agent.ID.String(), "account_id": agent.AccountID.String(), "reason": "agent closed"})
	if ledgerReason(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS {
		return false, nil
	}
	return err == nil, err
}
