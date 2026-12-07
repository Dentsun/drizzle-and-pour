package server

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/bank"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

const (
	bankApplied    = "applied"
	bankDuplicate  = "duplicate"
	uniqueViolated = "23505"
)

// ReceiveBankWebhook applies one ACH deposit or return from the bank, once per bank ID (ADR 0089). The signature is
// checked before anything is parsed or written. The row is committed as planned before the ledger posting, so a
// delivery that fails after it is finished by the bank's next one.
func (s *Server) ReceiveBankWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body could not be read")
		return
	}
	if !bank.Verify(s.webhookSecret, body, r.Header.Get("X-Drizzle-Signature")) {
		writeError(w, http.StatusUnauthorized, "invalid_signature", "signature does not match")
		return
	}
	m, err := bank.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if fail := s.recordBankMessage(r.Context(), m); fail != nil {
		fail.write(w)
		return
	}
	status, fail := s.applyBankMessage(r.Context(), m)
	if fail != nil {
		fail.write(w)
		return
	}
	writeValue(w, http.StatusOK, struct {
		Status string `json:"status"`
	}{status})
}

// recordBankMessage checks m against what is stored and commits its planned row, or finds the row an earlier
// delivery of the same message committed.
func (s *Server) recordBankMessage(ctx context.Context, m bank.Message) *refusal {
	q := db.New(s.pool)
	row := db.InsertBankTransferParams{BankTransferID: m.ID, Kind: m.Kind, AccountID: m.AccountID, AmountMinor: m.AmountMinor}
	switch m.Kind {
	case bank.KindDeposit:
		exists, err := q.AccountExists(ctx, m.AccountID)
		if err != nil {
			return internalFailure("find account", err)
		}
		if !exists {
			return &refusal{http.StatusUnprocessableEntity, "unknown_account", "account_id names no account"}
		}
	case bank.KindReturn:
		deposit, err := q.GetBankTransfer(ctx, m.ReturnOf)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return internalFailure("find deposit", err)
		}
		// A deposit that is not applied yet may be on its way: bank-sim retries this answer.
		if err != nil || deposit.Kind != bank.KindDeposit || deposit.Status != bankApplied {
			return &refusal{http.StatusUnprocessableEntity, "unknown_transfer", "return_of names no applied deposit"}
		}
		if deposit.AmountMinor != m.AmountMinor {
			return &refusal{http.StatusUnprocessableEntity, "amount_mismatch", "a return reverses the whole deposit"}
		}
		row.AccountID, row.ReturnOf = deposit.AccountID, &m.ReturnOf
	}
	_, err := q.InsertBankTransfer(ctx, row)
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, pgx.ErrNoRows) && (!errors.As(err, &pgErr) || pgErr.Code != uniqueViolated):
		return internalFailure("record bank transfer", err)
	}
	// A concurrent delivery of the same return can lose on return_of rather than on the ID, so look the ID up either way.
	stored, err := q.GetBankTransfer(ctx, m.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return &refusal{http.StatusUnprocessableEntity, "already_returned", "the deposit already has a return"}
	}
	if err != nil {
		return internalFailure("read bank transfer", err)
	}
	// The kind decides whether return_of is set (a table check), so comparing it only when stored is enough.
	if stored.Kind != row.Kind || stored.AccountID != row.AccountID || stored.AmountMinor != row.AmountMinor || stored.ReturnOf != nil && *stored.ReturnOf != m.ReturnOf {
		return &refusal{http.StatusBadRequest, "invalid_request", "this bank ID was already used for a different message"}
	}
	return nil
}

// applyBankMessage posts m's planned row to the ledger, marks it applied and writes bank_transfer.applied, in one
// transaction that holds the row: a concurrent delivery waits and then answers duplicate.
func (s *Server) applyBankMessage(ctx context.Context, m bank.Message) (string, *refusal) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", internalFailure("begin", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	locked, err := q.LockBankTransfer(ctx, m.ID)
	if err != nil {
		return "", internalFailure("lock bank transfer", err)
	}
	if locked.Status == bankApplied {
		return bankDuplicate, nil
	}
	customer := ledgerCode(locked.AccountID)
	typ, from, to, ref := "deposit_ach", "bank_cash", customer, map[string]any{"bank_transfer_id": m.ID}
	if m.Kind == bank.KindReturn {
		typ, from, to, ref = "ach_return", customer, "bank_cash", map[string]any{"return_id": m.ID, "return_of": m.ReturnOf}
	}
	if _, err := s.moveBetween(ctx, typ, m.LedgerKey(), from, to, m.AmountMinor, ref); err != nil {
		return "", ledgerFailure("ledger post "+typ, err)
	}
	ledgerCtx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	balance, err := s.ledger.GetBalance(ledgerCtx, &ledgerv1.GetBalanceRequest{
		Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: locked.LedgerAccountID.String()},
	})
	if err != nil {
		return "", ledgerFailure("ledger get balance", err)
	}
	if err := q.MarkBankTransferApplied(ctx, m.ID); err != nil {
		return "", internalFailure("mark bank transfer applied", err)
	}
	if err := s.publish(ctx, tx, aggregateBank, m.ID, "bank_transfer.applied", &eventsv1.BankTransferApplied{
		BankTransferId: m.ID, AccountId: locked.AccountID.String(), Kind: m.Kind, AmountMinor: m.AmountMinor,
		Overdrawn: balance.GetBalance().GetAvailableMinor() < 0,
	}); err != nil {
		return "", internalFailure("publish bank_transfer.applied", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", internalFailure("commit", err)
	}
	return bankApplied, nil
}
