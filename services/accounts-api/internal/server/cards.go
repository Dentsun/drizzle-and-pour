package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

func cardBody(c db.Card, number string) api.Card {
	card := api.Card{
		Id: c.ID, AccountId: c.AccountID, Last4: c.Last4, Expiry: c.Expiry, Status: api.CardStatus(c.Status),
		PerTxnLimitMinor: c.PerTxnLimitMinor, DailyLimitMinor: c.DailyLimitMinor, BlockedMccs: c.BlockedMccs,
	}
	if number != "" {
		card.Number = &number
	}
	return card
}

// newCard issues a card number and inserts the card with its HMAC and last four digits; the number itself is returned
// to the caller and kept nowhere. A sub-account's card comes from the agent range, any other card from the main range. A number that collides with another card's is replaced by a new draw.
func (s *Server) newCard(ctx context.Context, q *db.Queries, accountID uuid.UUID, subaccountID *uuid.UUID) (db.Card, string, *refusal) {
	prefix := pan.Prefix
	if subaccountID != nil {
		prefix = pan.AgentPrefix
	}
	for range maxPANKeyAttempts {
		number, err := pan.GenerateWithPrefix(nil, prefix)
		if err != nil {
			return db.Card{}, "", internalFailure("generate card number", err)
		}
		card, err := q.InsertCard(ctx, db.InsertCardParams{
			AccountID: accountID, SubaccountID: subaccountID, PanHmac: pan.Hash(s.panKey, number), Last4: pan.Last4(number),
			Expiry: cardExpiry(s.clock.Now()),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return db.Card{}, "", internalFailure("insert card", err)
		}
		return card, number, nil
	}
	return db.Card{}, "", internalFailure("insert card", errors.New("no free card number"))
}

// IssueCard issues a customer card. The key claim, the card, its card.created event and the stored reply share one
// transaction. The stored reply has no number: a replay returns the card without it (ADR 0042).
func (s *Server) IssueCard(w http.ResponseWriter, r *http.Request, id api.AccountId, params api.IssueCardParams) {
	if !validIdempotencyKey(params.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	// Looked up before the transaction opens: a second pool connection inside it could deadlock a small pool.
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	s.idempotent(w, r, customerScope(r, account.ID), params.IdempotencyKey, []byte{}, func(ctx context.Context, tx pgx.Tx, q *db.Queries) (outcome, *refusal) {
		card, number, fail := s.newCard(ctx, q, account.ID, nil)
		if fail != nil {
			return outcome{}, fail
		}
		if err := s.publish(ctx, tx, aggregateCard, card.ID.String(), "card.created", &eventsv1.CardCreated{Card: cardState(card, account.LedgerAccountID)}); err != nil {
			return outcome{}, internalFailure("publish card.created", err)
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

// GetCard returns one of the token's customer's own cards.
func (s *Server) GetCard(w http.ResponseWriter, r *http.Request, id api.CardId) {
	card, err := db.New(s.pool).GetCardForCustomer(r.Context(), db.GetCardForCustomerParams{ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such card")
		return
	}
	if err != nil {
		internalFailure("read card", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, cardBody(card, ""))
}

// UpdateCard freezes, unfreezes or changes limits and blocked categories. The card row is locked, so concurrent
// patches apply one after another; one that changes nothing writes no event.
func (s *Server) UpdateCard(w http.ResponseWriter, r *http.Request, id api.CardId) {
	var body api.CardPatch
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if body.Status != nil && *body.Status != api.CardPatchStatusActive && *body.Status != api.CardPatchStatusFrozen {
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be active or frozen")
		return
	}
	for _, limit := range []*int64{body.PerTxnLimitMinor, body.DailyLimitMinor} {
		if limit != nil && !validLimit(*limit) {
			writeError(w, http.StatusBadRequest, "invalid_request", "limits must be 1 to 999999999999")
			return
		}
	}
	var mccs []string
	if body.BlockedMccs != nil {
		var ok bool
		if mccs, ok = normalizeMCCs(*body.BlockedMccs); !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "blocked_mccs must be at most 100 four-digit codes")
			return
		}
	}

	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		internalFailure("begin", err).write(w)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	customer := customerFrom(ctx)
	card, err := q.LockCardForCustomer(ctx, db.LockCardForCustomerParams{ID: id, CustomerID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such card")
		return
	}
	if err != nil {
		internalFailure("lock card", err).write(w)
		return
	}
	if card.Status == "closed" {
		writeError(w, http.StatusConflict, "invalid_state", "the card is closed")
		return
	}
	next := db.UpdateCardParams{
		ID: card.ID, Status: card.Status, PerTxnLimitMinor: card.PerTxnLimitMinor, DailyLimitMinor: card.DailyLimitMinor, BlockedMccs: card.BlockedMccs,
	}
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
	if next.Status == card.Status && next.PerTxnLimitMinor == card.PerTxnLimitMinor && next.DailyLimitMinor == card.DailyLimitMinor &&
		slices.Equal(next.BlockedMccs, card.BlockedMccs) {
		writeValue(w, http.StatusOK, cardBody(card, ""))
		return
	}
	account, err := q.GetAccountForCustomer(ctx, db.GetAccountForCustomerParams{ID: card.AccountID, CustomerID: customer})
	if err != nil {
		internalFailure("read account", err).write(w)
		return
	}
	updated, err := q.UpdateCard(ctx, next)
	if err != nil {
		internalFailure("update card", err).write(w)
		return
	}
	if err := s.publish(ctx, tx, aggregateCard, updated.ID.String(), "card.updated", &eventsv1.CardUpdated{Card: cardState(updated, account.LedgerAccountID)}); err != nil {
		internalFailure("publish card.updated", err).write(w)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		internalFailure("commit", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, cardBody(updated, ""))
}
