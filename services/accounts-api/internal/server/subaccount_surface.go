package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

const (
	maxSubaccountPageLimit = 100
	maxSubaccountSearch    = 100 // characters, as the name column allows
)

// subaccountCursor is what next_cursor encodes: the sort it belongs to and the last row's keyset (latest use for recent, the
// week's count for active, always the ID). A bare UUID, which older versions issued, is a cursor for the newest sort.
type subaccountCursor struct {
	Sort string     `json:"s"`
	T    *time.Time `json:"t,omitempty"`
	N    int64      `json:"n,omitempty"`
	ID   uuid.UUID  `json:"id"`
}

func (c subaccountCursor) encode() string {
	b, _ := json.Marshal(c) // a string, a time, an integer and a UUID always marshal
	return base64.RawURLEncoding.EncodeToString(b)
}

// parseSubaccountCursor reads a cursor and reports whether it is one this API issued for sort.
func parseSubaccountCursor(raw string, sort api.ListSubaccountsParamsSort) (subaccountCursor, bool) {
	if id, err := uuid.Parse(raw); err == nil {
		return subaccountCursor{Sort: string(api.ListSubaccountsParamsSortNewest), ID: id}, sort == api.ListSubaccountsParamsSortNewest
	}
	var c subaccountCursor
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, c.Sort == string(sort) && c.ID != uuid.Nil
}

// ListSubaccounts lists the account's sub-accounts with their balances, card summaries and activity, one page at a time:
// newest first unless sort says otherwise, filtered by status and a name search. Balances are the ledger's, so there is no sort
// by balance.
func (s *Server) ListSubaccounts(w http.ResponseWriter, r *http.Request, id api.AccountId, params api.ListSubaccountsParams) {
	limit := defaultPageLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 || limit > maxSubaccountPageLimit {
		writeError(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 100")
		return
	}
	sort, status, q := api.ListSubaccountsParamsSortNewest, "", ""
	if params.Sort != nil {
		sort = *params.Sort
	}
	if !sort.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_request", "sort must be newest, recent or active")
		return
	}
	if params.Status != nil {
		if !params.Status.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_request", "status must be pending, active, frozen, closing or closed")
			return
		}
		status = string(*params.Status)
	}
	if params.Q != nil {
		if utf8.RuneCountInString(*params.Q) > maxSubaccountSearch {
			writeError(w, http.StatusBadRequest, "invalid_request", "q must be at most 100 characters")
			return
		}
		q = *params.Q
	}
	list := db.ListSubaccountsForAccountParams{Sort: string(sort), Status: status, Q: q, Since: s.activitySince(), Max: int32(limit + 1)} //nolint:gosec // limit is 1 to 100
	if params.Cursor != nil {
		c, ok := parseSubaccountCursor(*params.Cursor, sort)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "cursor is not one this API issued for this sort")
			return
		}
		list.HasAfter, list.AfterID = true, c.ID
		if sort == api.ListSubaccountsParamsSortRecent {
			list.AfterT = c.T
		}
		if sort == api.ListSubaccountsParamsSortActive {
			list.AfterN = c.N
		}
	}
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	list.AccountID = account.ID
	queries := db.New(s.pool)
	counts, err := queries.CountSubaccountsForAccount(r.Context(), db.CountSubaccountsForAccountParams{AccountID: account.ID, Status: status, Q: q})
	if err != nil {
		internalFailure("count sub-accounts", err).write(w)
		return
	}
	rows, err := queries.ListSubaccountsForAccount(r.Context(), list)
	if err != nil {
		internalFailure("list sub-accounts", err).write(w)
		return
	}
	page := api.SubaccountList{Subaccounts: []api.Subaccount{}, Matched: int(counts.Matched), Counts: api.SubaccountCounts{Total: int(counts.Total), Active: int(counts.Active), Frozen: int(counts.Frozen)}}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		cursor := last.Subaccount.ID.String() // newest keeps the form every client already handles
		// shortcut: a card use or the end of a day between two page reads moves a row in the recent and active orders, so a
		// walk can skip or repeat it then; refetch from the first page when the order must be exact.
		switch sort {
		case api.ListSubaccountsParamsSortRecent:
			cursor = subaccountCursor{Sort: string(sort), T: last.LastUsedAt, ID: last.Subaccount.ID}.encode()
		case api.ListSubaccountsParamsSortActive:
			cursor = subaccountCursor{Sort: string(sort), N: last.Transactions7d, ID: last.Subaccount.ID}.encode()
		}
		page.NextCursor = &cursor
	}
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	// shortcut: one ledger balance read per sub-account in turn, so a page of 100 can outrun the 3 s timeout; batch the reads when pages grow.
	for _, a := range rows {
		balance, fail := s.subaccountBalance(ctx, a.Subaccount)
		if fail != nil {
			fail.write(w)
			return
		}
		page.Subaccounts = append(page.Subaccounts, withReadSide(subaccountBody(a.Subaccount, balance), a.CardLast4, a.CardStatus, a.LastUsedAt, a.Transactions7d))
	}
	writeValue(w, http.StatusOK, page)
}

// ListSubaccountTransactions lists the sub-account like the account's own list.
func (s *Server) ListSubaccountTransactions(w http.ResponseWriter, r *http.Request, id api.SubaccountId, params api.ListSubaccountTransactionsParams) {
	page, ok := readActivityPaging(w, params.Limit, params.Cursor, params.From, params.To)
	if !ok {
		return
	}
	subaccount, ok := s.ownSubaccount(w, r, id)
	if !ok {
		return
	}
	if subaccount.LedgerAccountID == nil { // still pending: no ledger account, so nothing happened on it
		writeValue(w, http.StatusOK, api.ActivityPage{Holds: []api.Hold{}, Transactions: []api.Transaction{}})
		return
	}
	// A sub-account is funded only from its main account, never by a deposit, so it has no crypto posting to name.
	s.writeActivity(w, r, *subaccount.LedgerAccountID, subaccountLedgerCode(subaccount.AccountID, subaccount.ID), page, true)
}

// AllocateToSubaccount moves money from the main balance to the sub-account.
func (s *Server) AllocateToSubaccount(w http.ResponseWriter, r *http.Request, id api.SubaccountId, params api.AllocateToSubaccountParams) {
	s.moveMoney(w, r, id, params.IdempotencyKey, api.SubaccountMovementKindAllocation)
}

// ReturnFromSubaccount moves money from the sub-account back to the main balance.
func (s *Server) ReturnFromSubaccount(w http.ResponseWriter, r *http.Request, id api.SubaccountId, params api.ReturnFromSubaccountParams) {
	s.moveMoney(w, r, id, params.IdempotencyKey, api.SubaccountMovementKindReturn)
}

// moveMoney posts the movement under a ledger key that names the caller, the route's key and a request namespace. The
// namespace keeps a request's key from meeting the keys the service itself uses (alloc:<sub-account>:open, return:<sub-account>:close:<n>);
// the caller keeps two API clients that chose the same key string from sharing one posting (ADR 0051). The ledger call
// runs inside the key's transaction, as sign-up's does, so a refusal stores nothing and a repeat posts nothing.
func (s *Server) moveMoney(w http.ResponseWriter, r *http.Request, id uuid.UUID, key string, kind api.SubaccountMovementKind) {
	if !validIdempotencyKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	var req api.SubaccountMovementRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !validLimit(req.AmountMinor) {
		writeError(w, http.StatusBadRequest, "invalid_request", "amount_minor must be 1 to 999999999999")
		return
	}
	subaccount, ok := s.ownSubaccount(w, r, id)
	if !ok {
		return
	}
	fingerprint := sha256.Sum256([]byte(fmt.Sprintf("%s %d", kind, req.AmountMinor)))
	s.idempotent(w, r, customerScope(r, subaccount.ID), key, fingerprint[:], func(ctx context.Context, _ pgx.Tx, q *db.Queries) (outcome, *refusal) {
		locked, err := q.LockSubaccount(ctx, subaccount.ID)
		if err != nil {
			return outcome{}, internalFailure("lock sub-account", err)
		}
		if locked.Status != "active" && locked.Status != "frozen" {
			return outcome{}, &refusal{http.StatusConflict, "invalid_state", "the sub-account is " + locked.Status}
		}
		main, sub := ledgerCode(locked.AccountID), subaccountLedgerCode(locked.AccountID, locked.ID)
		typ, prefix, from, to := "agent_allocate", "alloc", main, sub
		if kind == api.SubaccountMovementKindReturn {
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
		stored, err := json.Marshal(api.SubaccountMovement{TransactionId: tid, SubaccountId: locked.ID, Kind: kind, AmountMinor: req.AmountMinor})
		if err != nil {
			return outcome{}, internalFailure("encode reply", err)
		}
		return outcome{status: http.StatusCreated, stored: stored}, nil
	})
}

// movementLedgerKey holds a digest of the request key, not the key: the ledger refuses keys over 256 bytes and a request
// key may be 255.
func movementLedgerKey(prefix string, subaccount uuid.UUID, who, key string) string {
	return fmt.Sprintf("%s:%s:req:%s:%x", prefix, subaccount, who, sha256.Sum256([]byte(key)))
}

// movesAmount reports whether tx is a debit of from and a credit of to, each of minor.
func movesAmount(tx *ledgerv1.Transaction, from, to string, minor int64) bool {
	e := tx.GetEntries()
	return len(e) == 2 &&
		e[0].GetAccountCode() == from && e[0].GetDirection() == ledgerv1.Direction_DIRECTION_DEBIT && e[0].GetAmountMinor() == minor &&
		e[1].GetAccountCode() == to && e[1].GetDirection() == ledgerv1.Direction_DIRECTION_CREDIT && e[1].GetAmountMinor() == minor
}

// ReplaceSubaccountCard closes the sub-account's open card and issues a new one in one transaction. subaccount.updated carries the new
// card's hash and expiry, which policy applies in place of the old (a sub-account's card publishes only sub-account events).
func (s *Server) ReplaceSubaccountCard(w http.ResponseWriter, r *http.Request, id api.SubaccountId, params api.ReplaceSubaccountCardParams) {
	if !validIdempotencyKey(params.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1 to 255 printable ASCII characters")
		return
	}
	subaccount, ok := s.ownSubaccount(w, r, id)
	if !ok {
		return
	}
	s.idempotent(w, r, customerScope(r, subaccount.ID), params.IdempotencyKey, []byte{}, func(ctx context.Context, tx pgx.Tx, q *db.Queries) (outcome, *refusal) {
		locked, err := q.LockSubaccount(ctx, subaccount.ID)
		if err != nil {
			return outcome{}, internalFailure("lock sub-account", err)
		}
		if locked.Status != "active" && locked.Status != "frozen" {
			return outcome{}, &refusal{http.StatusConflict, "invalid_state", "the sub-account is " + locked.Status}
		}
		if err := q.CloseCardOfSubaccount(ctx, &locked.ID); err != nil {
			return outcome{}, internalFailure("close old card", err)
		}
		card, number, fail := s.newCard(ctx, q, locked.AccountID, &locked.ID)
		if fail != nil {
			return outcome{}, fail
		}
		updated, err := q.UpdateSubaccount(ctx, currentParams(locked)) // raises the version, so policy applies the new card
		if err != nil {
			return outcome{}, internalFailure("update sub-account", err)
		}
		if err := s.publish(ctx, tx, aggregateSubaccount, updated.AccountID.String(), "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: subaccountState(updated, &card)}); err != nil {
			return outcome{}, internalFailure("publish subaccount.updated", err)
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
