package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/api"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 200
	// shortcut: at most 200 active holds are shown, with no signal when there are more; add a holds cursor when an account can hold that many (ADR 0041).
	maxActiveHolds = 200
)

// ownAccount loads the account only if it is the token's customer's. A foreign, unknown and missing account are
// the same 404, byte for byte.
func (s *Server) ownAccount(w http.ResponseWriter, r *http.Request, id uuid.UUID) (db.GetAccountForCustomerRow, bool) {
	account, err := db.New(s.pool).GetAccountForCustomer(r.Context(), db.GetAccountForCustomerParams{ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such account")
		return account, false
	}
	if err != nil {
		internalFailure("read account", err).write(w)
		return account, false
	}
	return account, true
}

// GetAccount returns the account with its balance from the ledger.
func (s *Server) GetAccount(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	if account, ok := s.ownAccount(w, r, id); ok {
		s.writeAccount(w, r, account)
	}
}

const usdcVisible = string(api.UsdcVisible)

// UpdateAccount sets the account mode (ADR 0090). Setting the mode the account already has changes nothing, so a repeat
// is safe without an Idempotency-Key. The guard keeps client tokens out: the mode is the customer's alone.
func (s *Server) UpdateAccount(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	var in api.AccountPatch
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !api.AccountMode(in.Mode).Valid() {
		writeError(w, http.StatusUnprocessableEntity, "invalid_mode", "mode must be usd or usdc_visible")
		return
	}
	account, err := db.New(s.pool).SetAccountMode(r.Context(), db.SetAccountModeParams{Mode: in.Mode, ID: id, CustomerID: customerFrom(r.Context())})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "no such account")
		return
	}
	if err != nil {
		internalFailure("set account mode", err).write(w)
		return
	}
	s.writeAccount(w, r, db.GetAccountForCustomerRow(account))
}

// GetDepositAddress returns the account's USDC deposit address from treasury, in usdc_visible only. In usd it writes
// exactly what an unknown account gets, so the reply does not reveal that the account has a crypto side.
func (s *Server) GetDepositAddress(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	if account.Mode != usdcVisible {
		writeError(w, http.StatusNotFound, "not_found", "no such account")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), treasuryTimeout)
	defer cancel()
	resp, err := s.treasury.GetDepositAddress(ctx, &treasuryv1.GetDepositAddressRequest{AccountId: account.ID.String()})
	if err != nil {
		upstreamFailure("treasury", "treasury get deposit address", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, api.DepositAddress{Address: resp.GetAddress()})
}

// writeAccount writes the account with its balance from the ledger.
func (s *Server) writeAccount(w http.ResponseWriter, r *http.Request, account db.GetAccountForCustomerRow) {
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	resp, err := s.ledger.GetBalance(ctx, &ledgerv1.GetBalanceRequest{
		Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: account.LedgerAccountID.String()},
	})
	if err != nil {
		ledgerFailure("ledger get balance", err).write(w)
		return
	}
	b := resp.GetBalance()
	writeValue(w, http.StatusOK, api.Account{
		Id: account.ID, CustomerId: account.CustomerID, Currency: b.GetCurrency(),
		Mode: api.AccountMode(account.Mode), Status: api.AccountStatus(account.Status), FundingSource: api.AccountFundingSource(account.FundingSource),
		PostedMinor: b.GetPostedMinor(), HeldMinor: b.GetHeldMinor(), AvailableMinor: b.GetAvailableMinor(),
		Overdrawn: b.GetAvailableMinor() < 0,
	})
}

// GetBalanceSummary returns Available (the main account's), Total (posted, summed over the main account and every
// sub-account) and Pending (active holds over the same accounts) from one ledger read, so the figures agree (ADR 0124).
func (s *Server) GetBalanceSummary(w http.ResponseWriter, r *http.Request, id api.AccountId) {
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	resp, err := s.ledger.SummarizeCustomer(ctx, &ledgerv1.SummarizeCustomerRequest{AccountCode: ledgerCode(account.ID)})
	if err != nil {
		ledgerFailure("ledger summarize customer", err).write(w)
		return
	}
	writeValue(w, http.StatusOK, api.BalanceSummary{
		Currency: resp.GetCurrency(), AvailableMinor: resp.GetMain().GetAvailableMinor(),
		TotalMinor: resp.GetTotalPostedMinor(), PendingMinor: resp.GetTotalHeldMinor(), SubaccountCount: int(resp.GetSubaccountCount()),
	})
}

// ListAccountTransactions returns the account's active holds (first page only) and its posted transactions, newest first.
func (s *Server) ListAccountTransactions(w http.ResponseWriter, r *http.Request, id api.AccountId, params api.ListAccountTransactionsParams) {
	page, ok := readActivityPaging(w, params.Limit, params.Cursor, params.From, params.To)
	if !ok {
		return
	}
	account, ok := s.ownAccount(w, r, id)
	if !ok {
		return
	}
	s.writeActivity(w, r, account.LedgerAccountID, ledgerCode(account.ID), page, account.Mode != usdcVisible)
}

// activityPaging is what an activity list asks for: a page size, where it starts, and the business dates (YYYY-MM-DD,
// either may be empty) the transactions must fall within.
type activityPaging struct {
	limit    int
	cursor   string
	from, to string
}

// readActivityPaging reads and checks the limit, cursor and date range of an activity list.
func readActivityPaging(w http.ResponseWriter, limitParam *int, cursorParam *string, fromParam, toParam *api.ActivityFrom) (p activityPaging, ok bool) {
	p.limit = defaultPageLimit
	if limitParam != nil {
		p.limit = *limitParam
	}
	if cursorParam != nil {
		p.cursor = *cursorParam
	}
	if p.limit < 1 || p.limit > maxPageLimit {
		writeError(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 200")
		return p, false
	}
	if _, err := uuid.Parse(p.cursor); p.cursor != "" && err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "cursor is not one this API issued")
		return p, false
	}
	if fromParam != nil {
		p.from = fromParam.Format(time.DateOnly)
	}
	if toParam != nil {
		p.to = toParam.Format(time.DateOnly)
	}
	if p.from != "" && p.to != "" && p.from > p.to {
		writeError(w, http.StatusBadRequest, "invalid_request", "from must not be after to")
		return p, false
	}
	return p, true
}

// publicType is the posting type as the API names it. The ledger keeps its stored names (ADR 0077). In usd mode a
// deposit from the chain is a plain deposit: nothing in that mode names USDC (ADR 0090).
func publicType(stored string, usd bool) string {
	switch stored {
	case "agent_allocate":
		return "subaccount_allocate"
	case "agent_return":
		return "subaccount_return"
	case "deposit_usdc":
		if usd {
			return "deposit"
		}
	}
	return stored
}

// writeActivity lists a ledger account's active holds (first page only) and posted transactions, newest first. code is
// the account's ledger code, which says which entries of a transaction are its own; usd names the postings for usd mode.
func (s *Server) writeActivity(w http.ResponseWriter, r *http.Request, ledgerAccountID uuid.UUID, code string, paging activityPaging, usd bool) {
	ctx, cancel := context.WithTimeout(r.Context(), ledgerTimeout)
	defer cancel()
	ledgerID := ledgerAccountID.String()
	page := api.ActivityPage{Holds: []api.Hold{}, Transactions: []api.Transaction{}}
	txs, err := s.ledger.ListTransactions(ctx, &ledgerv1.ListTransactionsRequest{
		AccountId: ledgerID, NewestFirst: true, Limit: int32(paging.limit), PageToken: paging.cursor, From: paging.from, To: paging.to, //nolint:gosec // limit is 1 to 200
	})
	if err != nil {
		ledgerFailure("ledger list transactions", err).write(w)
		return
	}
	for _, tx := range txs.GetTransactions() {
		tid, err := uuid.Parse(tx.GetId())
		if err != nil {
			internalFailure("transaction id", err).write(w)
			return
		}
		page.Transactions = append(page.Transactions, api.Transaction{
			Id: tid, Type: publicType(tx.GetType(), usd), BusinessDate: tx.GetBusinessDate(), AmountMinor: effectOn(code, tx), CreatedAt: tx.GetCreatedAt().AsTime(),
			SubaccountId: referencedSubaccount(tx),
		})
	}
	if next := txs.GetNextPageToken(); next != "" {
		page.NextCursor = &next
	}
	// Read after the transactions, in its own snapshot: a hold captured between the two reads drops out of both lists
	// for one refresh, where the other order would list it twice (ADR 0041).
	var active []*ledgerv1.Hold
	if paging.cursor == "" {
		holds, err := s.ledger.ListHolds(ctx, &ledgerv1.ListHoldsRequest{
			AccountId: ledgerID, NewestFirst: true, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, Limit: maxActiveHolds,
		})
		if err != nil {
			ledgerFailure("ledger list holds", err).write(w)
			return
		}
		active = holds.GetHolds()
		for _, h := range active {
			hid, err := uuid.Parse(h.GetId())
			if err != nil {
				internalFailure("hold id", err).write(w)
				return
			}
			page.Holds = append(page.Holds, api.Hold{
				Id: hid, LifecycleId: h.GetLifecycleId(), HeldMinor: h.GetHeldMinor(),
				ExpiresAt: h.GetExpiresAt().AsTime(), CreatedAt: h.GetCreatedAt().AsTime(),
			})
		}
	}
	if fail := s.addMerchantNames(r.Context(), &page, txs.GetTransactions(), active); fail != nil {
		fail.write(w)
		return
	}
	writeValue(w, http.StatusOK, page)
}

// effectOn is a transaction's signed effect on one customer account (a liability): credits add, debits subtract.
func effectOn(code string, tx *ledgerv1.Transaction) int64 {
	var sum int64
	for _, e := range tx.GetEntries() {
		if e.GetAccountCode() != code {
			continue
		}
		switch e.GetDirection() {
		case ledgerv1.Direction_DIRECTION_CREDIT:
			sum += e.GetAmountMinor()
		case ledgerv1.Direction_DIRECTION_DEBIT:
			sum -= e.GetAmountMinor()
		}
	}
	return sum
}
