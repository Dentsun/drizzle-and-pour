package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

const maxAgentPageLimit = 100

// ListAgents lists the account's agents with their balances, newest first, one page at a time.
func (s *Server) ListAgents(w http.ResponseWriter, r *http.Request, id api.AccountId, params api.ListAgentsParams) {
	limit := defaultPageLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	var after *uuid.UUID
	if params.Cursor != nil {
		c, err := uuid.Parse(*params.Cursor)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "cursor is not one this API issued")
			return
		}
		after = &c
	}
	if limit < 1 || limit > maxAgentPageLimit {
		writeError(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 100")
		return
	}
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	rows, err := db.New(s.pool).ListAgentsForAccount(r.Context(), db.ListAgentsForAccountParams{AccountID: account.ID, After: after, Max: int32(limit + 1)}) //nolint:gosec // limit is 1 to 100
	if err != nil {
		internalFailure("list agents", err).write(w)
		return
	}
	page := api.AgentList{Agents: []api.Agent{}}
	if len(rows) > limit {
		rows = rows[:limit]
		next := rows[limit-1].ID.String()
		page.NextCursor = &next
	}
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	// shortcut: one ledger balance read per agent in turn, so a page of 100 can outrun the 3 s timeout; batch the reads when pages grow.
	for _, a := range rows {
		balance, fail := s.agentBalance(ctx, a)
		if fail != nil {
			fail.write(w)
			return
		}
		page.Agents = append(page.Agents, agentBody(a, balance))
	}
	writeValue(w, http.StatusOK, page)
}

// ListAgentTransactions lists the agent's sub-account like the account's own list.
func (s *Server) ListAgentTransactions(w http.ResponseWriter, r *http.Request, id api.AgentId, params api.ListAgentTransactionsParams) {
	limit, cursor, ok := activityPaging(w, params.Limit, params.Cursor)
	if !ok {
		return
	}
	agent, ok := s.ownAgent(w, r, id)
	if !ok {
		return
	}
	if agent.LedgerAccountID == nil { // still pending: no sub-account, so nothing happened on it
		writeValue(w, http.StatusOK, api.ActivityPage{Holds: []api.Hold{}, Transactions: []api.Transaction{}})
		return
	}
	s.writeActivity(w, r, *agent.LedgerAccountID, agentLedgerCode(agent.AccountID, agent.ID), limit, cursor)
}

// AllocateToAgent moves money from the main balance to the agent's sub-account.
func (s *Server) AllocateToAgent(w http.ResponseWriter, r *http.Request, id api.AgentId, params api.AllocateToAgentParams) {
	s.moveMoney(w, r, id, params.IdempotencyKey, api.AgentMovementKindAllocation)
}

// ReturnFromAgent moves money from the agent's sub-account back to the main balance.
func (s *Server) ReturnFromAgent(w http.ResponseWriter, r *http.Request, id api.AgentId, params api.ReturnFromAgentParams) {
	s.moveMoney(w, r, id, params.IdempotencyKey, api.AgentMovementKindReturn)
}

// moveMoney posts the movement under a ledger key that names the caller, the route's key and a request namespace. The
// namespace keeps a request's key from meeting the keys the service itself uses (alloc:<agent>:open, return:<agent>:close:<n>);
// the caller keeps two API clients that chose the same key string from sharing one posting (ADR 0051). The ledger call
// runs inside the key's transaction, as sign-up's does, so a refusal stores nothing and a repeat posts nothing.
func (s *Server) moveMoney(w http.ResponseWriter, r *http.Request, id uuid.UUID, key string, kind api.AgentMovementKind) {
	if !validIdempotencyKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	var req api.AgentMovementRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !validLimit(req.AmountMinor) {
		writeError(w, http.StatusBadRequest, "invalid_request", "amount_minor must be 1 to 999999999999")
		return
	}
	agent, ok := s.ownAgent(w, r, id)
	if !ok {
		return
	}
	fingerprint := sha256.Sum256([]byte(fmt.Sprintf("%s %d", kind, req.AmountMinor)))
	s.idempotent(w, r, customerScope(r, agent.ID), key, fingerprint[:], func(ctx context.Context, _ pgx.Tx, q *db.Queries) (outcome, *refusal) {
		locked, err := q.LockAgent(ctx, agent.ID)
		if err != nil {
			return outcome{}, internalFailure("lock agent", err)
		}
		if locked.Status != "active" && locked.Status != "frozen" {
			return outcome{}, &refusal{http.StatusConflict, "invalid_state", "the agent is " + locked.Status}
		}
		main, sub := ledgerCode(locked.AccountID), agentLedgerCode(locked.AccountID, locked.ID)
		typ, prefix, from, to := "agent_allocate", "alloc", main, sub
		if kind == api.AgentMovementKindReturn {
			typ, prefix, from, to = "agent_return", "return", sub, main
		}
		who, reference := "owner", map[string]any{"agent_id": locked.ID.String(), "account_id": locked.AccountID.String(), "reason": "owner " + string(kind)}
		if p := principalFrom(ctx); p.IsClient() {
			who, reference["client_id"] = p.ClientID.String(), p.ClientID.String()
		}
		posted, err := s.moveBetween(ctx, typ, movementLedgerKey(prefix, locked.ID, who, key), from, to, req.AmountMinor, reference)
		if ledgerReason(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS {
			return outcome{}, &refusal{http.StatusUnprocessableEntity, "insufficient_funds", "not enough available funds to move " + string(kind)}
		}
		if err != nil {
			return outcome{}, ledgerFailure("ledger "+typ, err)
		}
		if !movesAmount(posted, from, to, req.AmountMinor) {
			return outcome{}, &refusal{http.StatusConflict, "idempotency_conflict", "the ledger already holds a different movement for this Idempotency-Key"}
		}
		tid, err := uuid.Parse(posted.GetId())
		if err != nil {
			return outcome{}, internalFailure("ledger transaction id", err)
		}
		stored, err := json.Marshal(api.AgentMovement{TransactionId: tid, AgentId: locked.ID, Kind: kind, AmountMinor: req.AmountMinor})
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		return outcome{status: http.StatusCreated, stored: stored}, nil
	})
}

// movementLedgerKey holds a digest of the request key, not the key: the ledger refuses keys over 256 bytes and a request
// key may be 255.
func movementLedgerKey(prefix string, agent uuid.UUID, who, key string) string {
	return fmt.Sprintf("%s:%s:req:%s:%x", prefix, agent, who, sha256.Sum256([]byte(key)))
}

// movesAmount reports whether tx is a debit of from and a credit of to, each of minor.
func movesAmount(tx *ledgerv1.Transaction, from, to string, minor int64) bool {
	e := tx.GetEntries()
	return len(e) == 2 &&
		e[0].GetAccountCode() == from && e[0].GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT && e[0].GetAmountMinor() == minor &&
		e[1].GetAccountCode() == to && e[1].GetDirection() == ledgerv1.Direction_DIRECTION_CREDIT && e[1].GetAmountMinor() == minor
}

// ReplaceAgentCard closes the agent's open card and issues a new one in one transaction. agent.updated carries the new
// card's hash and expiry, which policy applies in place of the old (an agent's card publishes only agent events).
func (s *Server) ReplaceAgentCard(w http.ResponseWriter, r *http.Request, id api.AgentId, params api.ReplaceAgentCardParams) {
	if !validIdempotencyKey(params.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	agent, ok := s.ownAgent(w, r, id)
	if !ok {
		return
	}
	s.idempotent(w, r, customerScope(r, agent.ID), params.IdempotencyKey, []byte{}, func(ctx context.Context, tx pgx.Tx, q *db.Queries) (outcome, *refusal) {
		locked, err := q.LockAgent(ctx, agent.ID)
		if err != nil {
			return outcome{}, internalFailure("lock agent", err)
		}
		if locked.Status != "active" && locked.Status != "frozen" {
			return outcome{}, &refusal{http.StatusConflict, "invalid_state", "the agent is " + locked.Status}
		}
		if err := q.CloseCardOfAgent(ctx, &locked.ID); err != nil {
			return outcome{}, internalFailure("close old card", err)
		}
		card, number, fail := s.newCard(ctx, q, locked.AccountID, &locked.ID)
		if fail != nil {
			return outcome{}, fail
		}
		updated, err := q.UpdateAgent(ctx, currentParams(locked)) // raises the version, so policy applies the new card
		if err != nil {
			return outcome{}, internalFailure("update agent", err)
		}
		if err := s.publish(ctx, tx, aggregateAgent, updated.AccountID.String(), "agent.updated", &eventsv1.AgentUpdated{Agent: agentState(updated, &card)}); err != nil {
			return outcome{}, internalFailure("publish agent.updated", err)
		}
		stored, err := json.Marshal(cardBody(card, ""))
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		shown, err := json.Marshal(cardBody(card, number))
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		return outcome{status: http.StatusCreated, stored: stored, shown: shown}, nil
	})
}
