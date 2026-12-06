package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

func agentLedgerCode(accountID, agentID uuid.UUID) string {
	return ledgerCode(accountID) + ":agent:" + agentID.String()
}

// ledgerReason is the reason a refused ledger call carries, or unspecified. Callers branch on it, never on the message.
func ledgerReason(err error) commonv1.Reason {
	for _, d := range status.Convert(err).Details() {
		if le, ok := d.(*ledgerv1.LedgerError); ok {
			return le.GetReason()
		}
	}
	return commonv1.Reason_REASON_UNSPECIFIED
}

// moveBetween posts an agent_allocate or agent_return of minor from one account code to the other under key and returns
// the ledger transaction. For a key the ledger has seen it returns the first posting, whatever this call asked for.
func (s *Server) moveBetween(ctx context.Context, typ, key, from, to string, minor int64, reference map[string]any) (*ledgerv1.Transaction, error) {
	ref, err := structpb.NewStruct(reference)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	resp, err := s.ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key, Type: typ, BusinessDate: s.clock.Now().Format(businessDateLayout), Reference: ref,
		Entries: []*ledgerv1.Entry{
			{AccountCode: from, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: minor},
			{AccountCode: to, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: minor},
		},
	})
	return resp.GetTransaction(), err
}

func agentBody(a db.Agent, balance *api.Balance) api.Agent {
	return api.Agent{
		Id: a.ID, AccountId: a.AccountID, Name: a.Name, ExternalRef: a.ExternalRef, Status: api.AgentStatus(a.Status),
		PerTxnLimitMinor: a.PerTxnLimitMinor, DailyLimitMinor: a.DailyLimitMinor,
		BlockedMccs: a.BlockedMccs, AllowedMerchants: a.AllowedMerchants, ExpiresAt: a.ExpiresAt, Version: a.Version,
		Allocation: api.Allocation{RequestedMinor: a.OpeningAllocationMinor, Status: api.AllocationStatus(a.OpeningAllocationStatus)},
		Balance:    balance,
	}
}

// agentSpec is a create request after validation, in the form that is fingerprinted and stored.
type agentSpec struct {
	Name             string     `json:"name"`
	ExternalRef      string     `json:"external_ref"`
	PerTxnLimitMinor int64      `json:"per_txn_limit_minor"`
	DailyLimitMinor  int64      `json:"daily_limit_minor"`
	BlockedMccs      []string   `json:"blocked_mccs"`
	AllowedMerchants []string   `json:"allowed_merchants"`
	ExpiresAt        *time.Time `json:"expires_at"`
	OpeningMinor     int64      `json:"opening_allocation_minor"`
}

func (a agentSpec) fingerprint() ([]byte, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// parseAgentSpec validates a create request. The message says what is wrong.
func (s *Server) parseAgentSpec(req api.AgentRequest) (agentSpec, string) {
	spec := agentSpec{
		Name: req.Name, ExternalRef: req.ExternalRef, PerTxnLimitMinor: defaultPerTxnLimitMinor, DailyLimitMinor: defaultDailyLimitMinor,
	}
	if !validName(spec.Name) {
		return spec, "name must be 1 to 100 characters with no control characters"
	}
	if !validIdempotencyKey(spec.ExternalRef) {
		return spec, "external_ref must be 1 to 255 printable ASCII characters"
	}
	if req.PerTxnLimitMinor != nil {
		spec.PerTxnLimitMinor = *req.PerTxnLimitMinor
	}
	if req.DailyLimitMinor != nil {
		spec.DailyLimitMinor = *req.DailyLimitMinor
	}
	if !validLimit(spec.PerTxnLimitMinor) || !validLimit(spec.DailyLimitMinor) {
		return spec, "limits must be 1 to 999999999999"
	}
	var ok bool
	if spec.BlockedMccs, ok = normalizeMCCs(deref(req.BlockedMccs)); !ok {
		return spec, "blocked_mccs must be at most 100 four-digit codes"
	}
	if spec.AllowedMerchants, ok = normalizeMerchants(deref(req.AllowedMerchants)); !ok {
		return spec, "allowed_merchants must be at most 100 merchant IDs of 1 to 15 printable ASCII characters"
	}
	if req.ExpiresAt != nil {
		exp := req.ExpiresAt.UTC()
		spec.ExpiresAt = &exp
	}
	if req.OpeningAllocationMinor != nil {
		spec.OpeningMinor = *req.OpeningAllocationMinor
		if spec.OpeningMinor < 0 || spec.OpeningMinor > maxMinor {
			return spec, "opening_allocation_minor must be 0 to 999999999999"
		}
	}
	return spec, ""
}

func deref[T any](p *[]T) []T {
	if p == nil {
		return nil
	}
	return *p
}

// CreateAgent runs the onboarding flow keyed by the account and external_ref (ADR 0043). Step 1 commits a pending row,
// so a request that fails part way leaves it for the next one to finish. Steps 2 to 5 (ledger sub-account, card,
// opening allocation, activation with agent.created) run in one transaction under the agent's row lock: a concurrent
// request waits and then sees the finished agent.
func (s *Server) CreateAgent(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	var req api.AgentRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	spec, problem := s.parseAgentSpec(req)
	if problem != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", problem)
		return
	}
	fingerprint, err := spec.fingerprint()
	if err != nil {
		internalFailure("fingerprint agent", err).write(w)
		return
	}
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}

	ctx := r.Context()
	q := db.New(s.pool)
	// Only a new agent needs a future expiry: a repeat of a create that has since expired must still reach finishAgent.
	if spec.ExpiresAt != nil && !spec.ExpiresAt.After(s.clock.Now()) {
		_, err := q.GetAgentByRef(ctx, db.GetAgentByRefParams{AccountID: account.ID, ExternalRef: spec.ExternalRef})
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "invalid_request", "expires_at must be in the future")
			return
		}
		if err != nil {
			internalFailure("claim agent", err).write(w)
			return
		}
	}
	var createdBy *uuid.UUID
	if p := principalFrom(ctx); p.IsClient() {
		createdBy = &p.ClientID
	}
	agentID, err := q.InsertAgent(ctx, db.InsertAgentParams{
		AccountID: account.ID, Name: spec.Name, ExternalRef: spec.ExternalRef, PerTxnLimitMinor: spec.PerTxnLimitMinor, DailyLimitMinor: spec.DailyLimitMinor,
		BlockedMccs: spec.BlockedMccs, AllowedMerchants: spec.AllowedMerchants, ExpiresAt: spec.ExpiresAt,
		CreateFingerprint: fingerprint, OpeningAllocationMinor: spec.OpeningMinor, CreatedByClientID: createdBy,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		var existing db.Agent
		if existing, err = q.GetAgentByRef(ctx, db.GetAgentByRefParams{AccountID: account.ID, ExternalRef: spec.ExternalRef}); err == nil {
			if !bytes.Equal(existing.CreateFingerprint, fingerprint) {
				writeError(w, http.StatusConflict, "idempotency_conflict", "this external_ref was used with a different agent")
				return
			}
			agentID = existing.ID
		}
	}
	if err != nil {
		internalFailure("claim agent", err).write(w)
		return
	}
	reply, created, fail := s.finishAgent(ctx, account, agentID)
	if fail != nil {
		fail.write(w)
		return
	}
	if created {
		writeValue(w, http.StatusCreated, reply)
		return
	}
	writeValue(w, http.StatusOK, reply)
}

// finishAgent does steps 2 to 5 of onboarding if the agent is still pending. created is true when this call did them.
func (s *Server) finishAgent(ctx context.Context, account db.GetAccountForCustomerRow, id uuid.UUID) (reply api.AgentWithCard, created bool, fail *refusal) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return reply, false, internalFailure("begin", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	agent, err := q.LockAgent(ctx, id)
	if err != nil {
		return reply, false, internalFailure("lock agent", err)
	}
	if agent.Status != "pending" {
		return s.storedAgent(ctx, q, agent)
	}

	sub := agentLedgerCode(account.ID, agent.ID)
	ledgerCtx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	acct, err := s.ledger.CreateAccount(ledgerCtx, &ledgerv1.CreateAccountRequest{Code: sub})
	if err != nil {
		return reply, false, ledgerFailure("ledger create agent account", err)
	}
	ledgerID, err := uuid.Parse(acct.GetAccount().GetId())
	if err != nil {
		return reply, false, internalFailure("ledger account id", err)
	}
	if err := q.SetAgentLedgerAccount(ctx, db.SetAgentLedgerAccountParams{ID: agent.ID, LedgerAccountID: &ledgerID}); err != nil {
		return reply, false, internalFailure("set agent ledger account", err)
	}
	card, number, fail := s.newCard(ctx, q, account.ID, &agent.ID)
	if fail != nil {
		return reply, false, fail
	}
	if agent.OpeningAllocationMinor > 0 {
		outcome := "allocated"
		_, err := s.moveBetween(ctx, "agent_allocate", "alloc:"+agent.ID.String()+":open", ledgerCode(account.ID), sub, agent.OpeningAllocationMinor,
			map[string]any{"agent_id": agent.ID.String(), "account_id": account.ID.String(), "reason": "opening allocation"})
		switch {
		case ledgerReason(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS:
			outcome = "refused" // not an error: the agent is created with a zero balance
		case err != nil:
			return reply, false, ledgerFailure("ledger opening allocation", err)
		}
		if err := q.SetOpeningAllocationStatus(ctx, db.SetOpeningAllocationStatusParams{ID: agent.ID, Status: outcome}); err != nil {
			return reply, false, internalFailure("set allocation status", err)
		}
	}
	active, err := q.ActivateAgent(ctx, agent.ID)
	if err != nil {
		return reply, false, internalFailure("activate agent", err)
	}
	if err := s.publish(ctx, tx, aggregateAgent, active.AccountID.String(), "agent.created", &eventsv1.AgentCreated{Agent: agentState(active, &card)}); err != nil {
		return reply, false, internalFailure("publish agent.created", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return reply, false, internalFailure("commit", err)
	}
	cb := cardBody(card, number)
	return api.AgentWithCard{Agent: agentBody(active, nil), Card: &cb}, true, nil
}

// storedAgent is a finished agent's state with its open card, if it has one, and never a card number.
func (s *Server) storedAgent(ctx context.Context, q *db.Queries, agent db.Agent) (api.AgentWithCard, bool, *refusal) {
	reply := api.AgentWithCard{Agent: agentBody(agent, nil)}
	card, err := q.GetOpenCardOfAgent(ctx, &agent.ID)
	switch {
	case err == nil:
		cb := cardBody(card, "")
		reply.Card = &cb
	case !errors.Is(err, pgx.ErrNoRows):
		return reply, false, internalFailure("read agent card", err)
	}
	return reply, false, nil
}

// GetAgent returns the agent with its sub-account's balance from the ledger.
func (s *Server) GetAgent(w http.ResponseWriter, r *http.Request, id api.AgentId) {
	agent, ok := s.ownAgent(w, r, id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	balance, fail := s.agentBalance(ctx, agent)
	if fail != nil {
		fail.write(w)
		return
	}
	writeValue(w, http.StatusOK, agentBody(agent, balance))
}

// ownAgent loads the agent only if its account is the token's customer's. A foreign and an unknown agent are the same 404.
func (s *Server) ownAgent(w http.ResponseWriter, r *http.Request, id uuid.UUID) (db.Agent, bool) {
	agent, err := db.New(s.pool).GetAgentForCustomer(r.Context(), db.GetAgentForCustomerParams{ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such agent")
		return agent, false
	}
	if err != nil {
		internalFailure("read agent", err).write(w)
		return agent, false
	}
	return agent, true
}

// agentBalance reads the sub-account's balance from the ledger; an agent that has no sub-account yet has none.
func (s *Server) agentBalance(ctx context.Context, agent db.Agent) (*api.Balance, *refusal) {
	if agent.LedgerAccountID == nil {
		return nil, nil
	}
	resp, err := s.ledger.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: agent.LedgerAccountID.String()}})
	if err != nil {
		return nil, ledgerFailure("ledger get agent balance", err)
	}
	b := resp.GetBalance()
	return &api.Balance{PostedMinor: b.GetPostedMinor(), HeldMinor: b.GetHeldMinor(), AvailableMinor: b.GetAvailableMinor()}, nil
}

// UpdateAgent changes an agent's rules or freezes and unfreezes it. The row is locked, so concurrent patches apply one
// after another; a change raises the version and publishes agent.updated, a patch that changes nothing does neither.
func (s *Server) UpdateAgent(w http.ResponseWriter, r *http.Request, id api.AgentId) {
	var body api.AgentPatch
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if body.Status != nil && *body.Status != api.AgentPatchStatusActive && *body.Status != api.AgentPatchStatusFrozen {
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be active or frozen")
		return
	}
	for _, limit := range []*int64{body.PerTxnLimitMinor, body.DailyLimitMinor} {
		if limit != nil && !validLimit(*limit) {
			writeError(w, http.StatusBadRequest, "invalid_request", "limits must be 1 to 999999999999")
			return
		}
	}
	var mccs, merchants []string
	var ok bool
	if body.BlockedMccs != nil {
		if mccs, ok = normalizeMCCs(*body.BlockedMccs); !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "blocked_mccs must be at most 100 four-digit codes")
			return
		}
	}
	if body.AllowedMerchants != nil {
		if merchants, ok = normalizeMerchants(*body.AllowedMerchants); !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "allowed_merchants must be at most 100 merchant IDs of 1 to 15 printable ASCII characters")
			return
		}
	}
	if body.ExpiresAt != nil && !body.ExpiresAt.After(s.clock.Now()) {
		writeError(w, http.StatusBadRequest, "invalid_request", "expires_at must be in the future")
		return
	}

	s.changeAgent(w, r, id, func(a db.Agent) (db.UpdateAgentParams, *refusal) {
		if a.Status != "active" && a.Status != "frozen" {
			return db.UpdateAgentParams{}, &refusal{http.StatusConflict, "invalid_state", "the agent is " + a.Status}
		}
		next := currentParams(a)
		if body.Status != nil {
			next.Status = string(*body.Status)
		}
		if body.PerTxnLimitMinor != nil {
			next.PerTxnLimitMinor = *body.PerTxnLimitMinor
		}
		if body.DailyLimitMinor != nil {
			next.DailyLimitMinor = *body.DailyLimitMinor
		}
		if body.BlockedMccs != nil {
			next.BlockedMccs = mccs
		}
		if body.AllowedMerchants != nil {
			next.AllowedMerchants = merchants
		}
		if body.ExpiresAt != nil {
			exp := body.ExpiresAt.UTC()
			next.ExpiresAt = &exp
		}
		return next, nil
	}, http.StatusOK)
}

// CloseAgent marks the agent closing, which declines like frozen. The closing job finishes the rest (ADR 0043).
func (s *Server) CloseAgent(w http.ResponseWriter, r *http.Request, id api.AgentId) {
	s.changeAgent(w, r, id, func(a db.Agent) (db.UpdateAgentParams, *refusal) {
		// A pending agent's ledger account is not recorded yet, though an opening allocation may already sit on it: closing
		// now would strand those funds. The create request finishes it first.
		if a.Status == "pending" {
			return db.UpdateAgentParams{}, &refusal{http.StatusConflict, "invalid_state", "the agent is still being created: repeat the create request, then close it"}
		}
		next := currentParams(a)
		if a.Status != "closing" && a.Status != "closed" {
			next.Status = "closing"
		}
		return next, nil
	}, http.StatusAccepted)
}

// currentParams is the row as it stands, for decide functions to change.
func currentParams(a db.Agent) db.UpdateAgentParams {
	return db.UpdateAgentParams{
		ID: a.ID, Status: a.Status, PerTxnLimitMinor: a.PerTxnLimitMinor, DailyLimitMinor: a.DailyLimitMinor,
		BlockedMccs: a.BlockedMccs, AllowedMerchants: a.AllowedMerchants, ExpiresAt: a.ExpiresAt,
	}
}

// changeAgent locks the token's customer's agent, applies decide, and writes the new row with agent.updated in one
// transaction. decide returns the row to write; a result equal to the current row writes nothing.
func (s *Server) changeAgent(w http.ResponseWriter, r *http.Request, id uuid.UUID, decide func(db.Agent) (db.UpdateAgentParams, *refusal), okStatus int) {
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		internalFailure("begin", err).write(w)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	agent, err := q.LockAgentForCustomer(ctx, db.LockAgentForCustomerParams{ID: id, CustomerID: customerFrom(ctx)})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such agent")
		return
	}
	if err != nil {
		internalFailure("lock agent", err).write(w)
		return
	}
	next, fail := decide(agent)
	if fail != nil {
		fail.write(w)
		return
	}
	if next.Status == agent.Status && next.PerTxnLimitMinor == agent.PerTxnLimitMinor && next.DailyLimitMinor == agent.DailyLimitMinor &&
		slices.Equal(next.BlockedMccs, agent.BlockedMccs) && slices.Equal(next.AllowedMerchants, agent.AllowedMerchants) &&
		sameTime(next.ExpiresAt, agent.ExpiresAt) {
		writeValue(w, okStatus, agentBody(agent, nil))
		return
	}
	updated, err := q.UpdateAgent(ctx, next)
	if err != nil {
		internalFailure("update agent", err).write(w)
		return
	}
	card, err := openCard(ctx, q, updated)
	if err != nil {
		internalFailure("read agent card", err).write(w)
		return
	}
	if err := s.publish(ctx, tx, aggregateAgent, updated.AccountID.String(), "agent.updated", &eventsv1.AgentUpdated{Agent: agentState(updated, card)}); err != nil {
		internalFailure("publish agent.updated", err).write(w)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		internalFailure("commit", err).write(w)
		return
	}
	writeValue(w, okStatus, agentBody(updated, nil))
}

// openCard is the agent's card that is not closed, or nil when it has none.
func openCard(ctx context.Context, q *db.Queries, a db.Agent) (*db.Card, error) {
	card, err := q.GetOpenCardOfAgent(ctx, &a.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// sameTime compares expiry times at the database's microsecond precision.
func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond))
}
