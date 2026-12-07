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
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

// subaccountLedgerCode is the sub-account's ledger account code.
func subaccountLedgerCode(accountID, subaccountID uuid.UUID) string {
	// The ledger keeps its stored code shape: ledger codes are append-only (ADR 0077).
	return ledgerCode(accountID) + ":agent:" + subaccountID.String()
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

// moveBetween posts a two-entry transaction of type typ (such as agent_allocate, whose name the ledger keeps) of minor
// from one account code to the other under key and returns the ledger transaction. For a key the ledger has seen it returns the first posting, whatever this call asked for.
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

func subaccountBody(a db.Subaccount, balance *api.Balance) api.Subaccount {
	return api.Subaccount{
		Id: a.ID, AccountId: a.AccountID, Name: a.Name, Reference: a.Reference, Status: api.SubaccountStatus(a.Status),
		PerTxnLimitMinor: a.PerTxnLimitMinor, DailyLimitMinor: a.DailyLimitMinor,
		BlockedMccs: a.BlockedMccs, AllowedMerchants: a.AllowedMerchants, ExpiresAt: a.ExpiresAt, Version: a.Version,
		Allocation: api.Allocation{RequestedMinor: a.OpeningAllocationMinor, Status: api.AllocationStatus(a.OpeningAllocationStatus)},
		Balance:    balance,
	}
}

// activityWindowDays is how many UTC days the seven-day count covers, today included.
const activityWindowDays = 7

// activitySince is the first UTC day the seven-day count covers. Today comes from the server clock, never the database.
func (s *Server) activitySince() pgtype.Date {
	today := s.clock.Now().UTC().Truncate(24 * time.Hour)
	return pgtype.Date{Time: today.AddDate(0, 0, 1-activityWindowDays), Valid: true}
}

// withReadSide adds what only GET and the list carry: the open card's last four and status (never its number), the time of
// the latest card use and the seven-day count.
func withReadSide(body api.Subaccount, last4, cardStatus *string, lastUsedAt *time.Time, transactions7d int64) api.Subaccount {
	if last4 != nil && cardStatus != nil {
		body.Card = &api.CardSummary{Last4: *last4, Status: api.CardSummaryStatus(*cardStatus)}
	}
	body.LastUsedAt, body.Transactions7d = lastUsedAt, &transactions7d
	return body
}

// subaccountSpec is a create request after validation, in the form that is fingerprinted and stored.
type subaccountSpec struct {
	Name             string     `json:"name"`
	Reference        string     `json:"external_ref"` // stored fingerprints hash this tag
	PerTxnLimitMinor int64      `json:"per_txn_limit_minor"`
	DailyLimitMinor  int64      `json:"daily_limit_minor"`
	BlockedMccs      []string   `json:"blocked_mccs"`
	AllowedMerchants []string   `json:"allowed_merchants"`
	ExpiresAt        *time.Time `json:"expires_at"`
	OpeningMinor     int64      `json:"opening_allocation_minor"`
}

func (a subaccountSpec) fingerprint() ([]byte, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// parseSubaccountSpec validates a create request. The message says what is wrong.
func (s *Server) parseSubaccountSpec(req api.SubaccountRequest) (subaccountSpec, string) {
	spec := subaccountSpec{
		Name: req.Name, Reference: req.Reference, PerTxnLimitMinor: defaultPerTxnLimitMinor, DailyLimitMinor: defaultDailyLimitMinor,
	}
	if !validName(spec.Name) {
		return spec, "name must be 1 to 100 characters with no control characters"
	}
	if !validIdempotencyKey(spec.Reference) {
		return spec, "reference must be 1 to 255 printable ASCII characters"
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

// CreateSubaccount runs the onboarding flow keyed by the account and reference (ADR 0043). Step 1 commits a pending row,
// so a request that fails part way leaves it for the next one to finish. Steps 2 to 5 (ledger account, card,
// opening allocation, activation with subaccount.created) run in one transaction under the sub-account's row lock: a concurrent
// request waits and then sees the finished sub-account.
func (s *Server) CreateSubaccount(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	var req api.SubaccountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	spec, problem := s.parseSubaccountSpec(req)
	if problem != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", problem)
		return
	}
	fingerprint, err := spec.fingerprint()
	if err != nil {
		internalFailure("fingerprint sub-account", err).write(w)
		return
	}
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}

	ctx := r.Context()
	q := db.New(s.pool)
	// Only a new sub-account needs a future expiry: a repeat of a create that has since expired must still reach finishSubaccount.
	if spec.ExpiresAt != nil && !spec.ExpiresAt.After(s.clock.Now()) {
		_, err := q.GetSubaccountByRef(ctx, db.GetSubaccountByRefParams{AccountID: account.ID, Reference: spec.Reference})
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "invalid_request", "expires_at must be in the future")
			return
		}
		if err != nil {
			internalFailure("claim sub-account", err).write(w)
			return
		}
	}
	var createdBy *uuid.UUID
	if p := principalFrom(ctx); p.IsClient() {
		createdBy = &p.ClientID
	}
	subaccountID, err := q.InsertSubaccount(ctx, db.InsertSubaccountParams{
		AccountID: account.ID, Name: spec.Name, Reference: spec.Reference, PerTxnLimitMinor: spec.PerTxnLimitMinor, DailyLimitMinor: spec.DailyLimitMinor,
		BlockedMccs: spec.BlockedMccs, AllowedMerchants: spec.AllowedMerchants, ExpiresAt: spec.ExpiresAt,
		CreateFingerprint: fingerprint, OpeningAllocationMinor: spec.OpeningMinor, CreatedByClientID: createdBy,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		var existing db.Subaccount
		if existing, err = q.GetSubaccountByRef(ctx, db.GetSubaccountByRefParams{AccountID: account.ID, Reference: spec.Reference}); err == nil {
			if !bytes.Equal(existing.CreateFingerprint, fingerprint) {
				writeError(w, http.StatusConflict, "idempotency_conflict", "this reference was used with a different sub-account")
				return
			}
			subaccountID = existing.ID
		}
	}
	if err != nil {
		internalFailure("claim sub-account", err).write(w)
		return
	}
	reply, created, fail := s.finishSubaccount(ctx, account, subaccountID)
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

// finishSubaccount does steps 2 to 5 of onboarding if the sub-account is still pending. created is true when this call did them.
func (s *Server) finishSubaccount(ctx context.Context, account db.GetAccountForCustomerRow, id uuid.UUID) (reply api.SubaccountWithCard, created bool, fail *refusal) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return reply, false, internalFailure("begin", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	subaccount, err := q.LockSubaccount(ctx, id)
	if err != nil {
		return reply, false, internalFailure("lock sub-account", err)
	}
	if subaccount.Status != "pending" {
		return s.storedSubaccount(ctx, q, subaccount)
	}

	sub := subaccountLedgerCode(account.ID, subaccount.ID)
	ledgerCtx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	acct, err := s.ledger.CreateAccount(ledgerCtx, &ledgerv1.CreateAccountRequest{Code: sub})
	if err != nil {
		return reply, false, ledgerFailure("ledger create sub-account", err)
	}
	ledgerID, err := uuid.Parse(acct.GetAccount().GetId())
	if err != nil {
		return reply, false, internalFailure("ledger account id", err)
	}
	if err := q.SetSubaccountLedgerAccount(ctx, db.SetSubaccountLedgerAccountParams{ID: subaccount.ID, LedgerAccountID: &ledgerID}); err != nil {
		return reply, false, internalFailure("set sub-account ledger account", err)
	}
	card, number, fail := s.newCard(ctx, q, account.ID, &subaccount.ID)
	if fail != nil {
		return reply, false, fail
	}
	if subaccount.OpeningAllocationMinor > 0 {
		outcome := "allocated"
		_, err := s.moveBetween(ctx, "agent_allocate", "alloc:"+subaccount.ID.String()+":open", ledgerCode(account.ID), sub, subaccount.OpeningAllocationMinor,
			map[string]any{"agent_id": subaccount.ID.String(), "account_id": account.ID.String(), "reason": "opening allocation"})
		switch {
		case ledgerReason(err) == commonv1.Reason_REASON_INSUFFICIENT_FUNDS:
			outcome = "refused" // not an error: the sub-account is created with a zero balance
		case err != nil:
			return reply, false, ledgerFailure("ledger opening allocation", err)
		}
		if err := q.SetOpeningAllocationStatus(ctx, db.SetOpeningAllocationStatusParams{ID: subaccount.ID, Status: outcome}); err != nil {
			return reply, false, internalFailure("set allocation status", err)
		}
	}
	active, err := q.ActivateSubaccount(ctx, subaccount.ID)
	if err != nil {
		return reply, false, internalFailure("activate sub-account", err)
	}
	if err := s.publish(ctx, tx, aggregateSubaccount, active.AccountID.String(), "subaccount.created", &eventsv1.SubaccountCreated{Subaccount: subaccountState(active, &card)}); err != nil {
		return reply, false, internalFailure("publish subaccount.created", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return reply, false, internalFailure("commit", err)
	}
	cb := cardBody(card, number)
	return api.SubaccountWithCard{Subaccount: subaccountBody(active, nil), Card: &cb}, true, nil
}

// storedSubaccount is a finished sub-account's state with its open card, if it has one, and never a card number.
func (s *Server) storedSubaccount(ctx context.Context, q *db.Queries, subaccount db.Subaccount) (api.SubaccountWithCard, bool, *refusal) {
	reply := api.SubaccountWithCard{Subaccount: subaccountBody(subaccount, nil)}
	card, err := q.GetOpenCardOfSubaccount(ctx, &subaccount.ID)
	switch {
	case err == nil:
		cb := cardBody(card, "")
		reply.Card = &cb
	case !errors.Is(err, pgx.ErrNoRows):
		return reply, false, internalFailure("read sub-account card", err)
	}
	return reply, false, nil
}

// GetSubaccount returns the sub-account with its balance from the ledger.
func (s *Server) GetSubaccount(w http.ResponseWriter, r *http.Request, id api.SubaccountId) {
	subaccount, ok := s.ownSubaccount(w, r, id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	balance, fail := s.subaccountBalance(ctx, subaccount)
	if fail != nil {
		fail.write(w)
		return
	}
	rs, err := db.New(s.pool).GetSubaccountReadSide(r.Context(), db.GetSubaccountReadSideParams{ID: subaccount.ID, Since: s.activitySince()})
	if err != nil {
		internalFailure("read sub-account activity", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, withReadSide(subaccountBody(subaccount, balance), rs.CardLast4, rs.CardStatus, rs.LastUsedAt, rs.Transactions7d))
}

// ownSubaccount loads the sub-account only if its account is the token's customer's. A foreign and an unknown sub-account are the same 404.
func (s *Server) ownSubaccount(w http.ResponseWriter, r *http.Request, id uuid.UUID) (db.Subaccount, bool) {
	subaccount, err := db.New(s.pool).GetSubaccountForCustomer(r.Context(), db.GetSubaccountForCustomerParams{ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such sub-account")
		return subaccount, false
	}
	if err != nil {
		internalFailure("read sub-account", err).write(w)
		return subaccount, false
	}
	return subaccount, true
}

// subaccountBalance reads the sub-account's balance from the ledger; a sub-account that has no ledger account yet has none.
func (s *Server) subaccountBalance(ctx context.Context, subaccount db.Subaccount) (*api.Balance, *refusal) {
	if subaccount.LedgerAccountID == nil {
		return nil, nil
	}
	resp, err := s.ledger.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: subaccount.LedgerAccountID.String()}})
	if err != nil {
		return nil, ledgerFailure("ledger get sub-account balance", err)
	}
	b := resp.GetBalance()
	return &api.Balance{PostedMinor: b.GetPostedMinor(), HeldMinor: b.GetHeldMinor(), AvailableMinor: b.GetAvailableMinor()}, nil
}

// UpdateSubaccount changes a sub-account's rules or freezes and unfreezes it. The row is locked, so concurrent patches apply one
// after another; a change raises the version and publishes subaccount.updated, a patch that changes nothing does neither.
func (s *Server) UpdateSubaccount(w http.ResponseWriter, r *http.Request, id api.SubaccountId) {
	var body api.SubaccountPatch
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if body.Status != nil && *body.Status != api.SubaccountPatchStatusActive && *body.Status != api.SubaccountPatchStatusFrozen {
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

	s.changeSubaccount(w, r, id, func(a db.Subaccount) (db.UpdateSubaccountParams, *refusal) {
		if a.Status != "active" && a.Status != "frozen" {
			return db.UpdateSubaccountParams{}, &refusal{http.StatusConflict, "invalid_state", "the sub-account is " + a.Status}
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

// CloseSubaccount marks the sub-account closing, which declines like frozen. The closing job finishes the rest (ADR 0043).
func (s *Server) CloseSubaccount(w http.ResponseWriter, r *http.Request, id api.SubaccountId) {
	s.changeSubaccount(w, r, id, func(a db.Subaccount) (db.UpdateSubaccountParams, *refusal) {
		// A pending sub-account's ledger account is not recorded yet, though an opening allocation may already sit on it: closing
		// now would strand those funds. The create request finishes it first.
		if a.Status == "pending" {
			return db.UpdateSubaccountParams{}, &refusal{http.StatusConflict, "invalid_state", "the sub-account is still being created: repeat the create request, then close it"}
		}
		next := currentParams(a)
		if a.Status != "closing" && a.Status != "closed" {
			next.Status = "closing"
		}
		return next, nil
	}, http.StatusAccepted)
}

// currentParams is the row as it stands, for decide functions to change.
func currentParams(a db.Subaccount) db.UpdateSubaccountParams {
	return db.UpdateSubaccountParams{
		ID: a.ID, Status: a.Status, PerTxnLimitMinor: a.PerTxnLimitMinor, DailyLimitMinor: a.DailyLimitMinor,
		BlockedMccs: a.BlockedMccs, AllowedMerchants: a.AllowedMerchants, ExpiresAt: a.ExpiresAt,
	}
}

// changeSubaccount locks the token's customer's sub-account, applies decide, and writes the new row with subaccount.updated in one
// transaction. decide returns the row to write; a result equal to the current row writes nothing.
func (s *Server) changeSubaccount(w http.ResponseWriter, r *http.Request, id uuid.UUID, decide func(db.Subaccount) (db.UpdateSubaccountParams, *refusal), okStatus int) {
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		internalFailure("begin", err).write(w)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	subaccount, err := q.LockSubaccountForCustomer(ctx, db.LockSubaccountForCustomerParams{ID: id, CustomerID: customerFrom(ctx)})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such sub-account")
		return
	}
	if err != nil {
		internalFailure("lock sub-account", err).write(w)
		return
	}
	next, fail := decide(subaccount)
	if fail != nil {
		fail.write(w)
		return
	}
	if next.Status == subaccount.Status && next.PerTxnLimitMinor == subaccount.PerTxnLimitMinor && next.DailyLimitMinor == subaccount.DailyLimitMinor &&
		slices.Equal(next.BlockedMccs, subaccount.BlockedMccs) && slices.Equal(next.AllowedMerchants, subaccount.AllowedMerchants) &&
		sameTime(next.ExpiresAt, subaccount.ExpiresAt) {
		writeValue(w, okStatus, subaccountBody(subaccount, nil))
		return
	}
	updated, err := q.UpdateSubaccount(ctx, next)
	if err != nil {
		internalFailure("update sub-account", err).write(w)
		return
	}
	card, err := openCard(ctx, q, updated)
	if err != nil {
		internalFailure("read sub-account card", err).write(w)
		return
	}
	if err := s.publish(ctx, tx, aggregateSubaccount, updated.AccountID.String(), "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: subaccountState(updated, card)}); err != nil {
		internalFailure("publish subaccount.updated", err).write(w)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		internalFailure("commit", err).write(w)
		return
	}
	writeValue(w, okStatus, subaccountBody(updated, nil))
}

// openCard is the sub-account's card that is not closed, or nil when it has none.
func openCard(ctx context.Context, q *db.Queries, a db.Subaccount) (*db.Card, error) {
	card, err := q.GetOpenCardOfSubaccount(ctx, &a.ID)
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
