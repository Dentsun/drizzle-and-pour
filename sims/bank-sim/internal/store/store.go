// Package store is bank-sim's account in Postgres: transfers, returns, debits, the statement and the fault switches.
// Every method that records an entry does it, and the webhook delivery that announces it, in one transaction.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/db"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/faults"
	"github.com/Dentsun/drizzle-and-pour/sims/bank-sim/internal/webhook"
)

// What a caller can be told. The API maps each to its error code.
var (
	ErrNotFound            = errors.New("no such transfer")
	ErrIdempotencyConflict = errors.New("the key was used with a different request")
	ErrAlreadyReturned     = errors.New("the transfer was already returned")
	ErrInsufficientFunds   = errors.New("the balance is lower than the debit")
	ErrBankUnavailable     = errors.New("the bank is not answering")
)

// Store is the bank's record. pool is the bank_sim_app pool.
type Store struct {
	pool  *pgxpool.Pool
	q     *db.Queries
	clock clock.Clock
}

// New builds a Store.
func New(pool *pgxpool.Pool, clk clock.Clock) *Store {
	return &Store{pool: pool, q: db.New(pool), clock: clk}
}

func newID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.Must(uuid.NewV7()).String(), "-", "")
}

// Transfer is an inbound transfer as the API reports it. Status is pending until accounts-api acknowledged the webhook,
// then delivered, or failed when accounts-api refused it for good.
type Transfer struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Return is a return as the API reports it.
type Return struct {
	ReturnID    string `json:"return_id"`
	TransferID  string `json:"transfer_id"`
	AmountMinor int64  `json:"amount_minor"`
	Status      string `json:"status"`
}

// Debit is a debit as the API reports it.
type Debit struct {
	ID          string `json:"id"`
	AmountMinor int64  `json:"amount_minor"`
}

// Entry is one line of a statement.
type Entry struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	AmountMinor int64     `json:"amount_minor"`
	Ref         string    `json:"ref"`
	CreatedAt   time.Time `json:"created_at"`
}

// Statement is the bank's report for a business date.
type Statement struct {
	BusinessDate string  `json:"business_date"`
	ClosingMinor int64   `json:"closing_balance_minor"`
	Entries      []Entry `json:"entries"`
}

func (s *Store) inTx(ctx context.Context, fn func(q *db.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(s.q.WithTx(tx)) })
}

// status is the webhook delivery's state: pending until accounts-api acknowledged it, delivered after a 2xx, failed once
// accounts-api refused it for good (a 4xx that is not retried).
func status(ctx context.Context, q *db.Queries, ref string) (string, error) {
	return q.DeliveryStatus(ctx, ref)
}

// TransferState is a stored transfer as a read reports it: the account it funds, its amount and its status.
type TransferState struct {
	ID          string    `json:"id"`
	AccountID   uuid.UUID `json:"account_id"`
	AmountMinor int64     `json:"amount_minor"`
	Status      string    `json:"status"`
}

// GetTransfer reads a transfer and its current status. It writes nothing; an unknown ID is ErrNotFound.
func (s *Store) GetTransfer(ctx context.Context, id string) (TransferState, error) {
	t, err := s.q.GetTransfer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return TransferState{}, ErrNotFound
	}
	if err != nil {
		return TransferState{}, err
	}
	st, err := status(ctx, s.q, id)
	return TransferState{ID: t.ID, AccountID: t.AccountID, AmountMinor: t.AmountMinor, Status: st}, err
}

// CreateTransfer records an inbound transfer once per key. created is false for a repeat, which returns the stored
// transfer with its current status; the same key with another account or amount is ErrIdempotencyConflict.
func (s *Store) CreateTransfer(ctx context.Context, key string, accountID uuid.UUID, amountMinor int64) (out Transfer, created bool, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		now := s.clock.Now()
		row, err := q.InsertTransfer(ctx, db.InsertTransferParams{ID: newID("bt_"), IdempotencyKey: key, AccountID: accountID, AmountMinor: amountMinor, Now: now})
		if errors.Is(err, pgx.ErrNoRows) {
			prior, err := q.GetTransferByKey(ctx, key)
			if err != nil {
				return err
			}
			if prior.AccountID != accountID || prior.AmountMinor != amountMinor {
				return ErrIdempotencyConflict
			}
			st, err := status(ctx, q, prior.ID)
			out = Transfer{ID: prior.ID, Status: st}
			return err
		}
		if err != nil {
			return err
		}
		body, err := json.Marshal(webhook.Deposit{Type: "deposit", BankTransferID: row.ID, AccountID: accountID.String(), AmountMinor: amountMinor})
		if err != nil {
			return err
		}
		out, created = Transfer{ID: row.ID, Status: "pending"}, true
		return q.InsertDelivery(ctx, db.InsertDeliveryParams{Ref: row.ID, Body: body, Now: now})
	})
	return out, created, err
}

// CreateReturn reverses the whole of a transfer, once. A repeat of the same return answers the stored one (created is
// false); another return of the same transfer is ErrAlreadyReturned, and the return ID of another transfer is
// ErrIdempotencyConflict. A return is never refused for balance.
func (s *Store) CreateReturn(ctx context.Context, returnID, transferID string) (out Return, created bool, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		transfer, err := q.GetTransfer(ctx, transferID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		now := s.clock.Now()
		row, err := q.InsertReturn(ctx, db.InsertReturnParams{ReturnID: returnID, TransferID: transferID, AmountMinor: transfer.AmountMinor, Now: now})
		if errors.Is(err, pgx.ErrNoRows) {
			prior, err := q.GetReturn(ctx, returnID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAlreadyReturned // the transfer has a return under another ID
			}
			if err != nil {
				return err
			}
			if prior.TransferID != transferID {
				return ErrIdempotencyConflict
			}
			st, err := status(ctx, q, prior.ReturnID)
			out = Return{ReturnID: prior.ReturnID, TransferID: prior.TransferID, AmountMinor: prior.AmountMinor, Status: st}
			return err
		}
		if err != nil {
			return err
		}
		body, err := json.Marshal(webhook.Return{Type: "return", ReturnID: returnID, ReturnOf: transferID, AmountMinor: row.AmountMinor})
		if err != nil {
			return err
		}
		out, created = Return{ReturnID: row.ReturnID, TransferID: row.TransferID, AmountMinor: row.AmountMinor, Status: "pending"}, true
		return q.InsertDelivery(ctx, db.InsertDeliveryParams{Ref: returnID, Body: body, Now: now})
	})
	return out, created, err
}

// CreateDebit takes amountMinor out once per key. A repeat answers the stored debit (created is false) even while the
// debit_failures fault is counting down. A debit that fails by fault or for balance records nothing.
func (s *Store) CreateDebit(ctx context.Context, key string, amountMinor int64) (out Debit, created bool, err error) {
	var unavailable bool
	err = s.inTx(ctx, func(q *db.Queries) error {
		// Debits queue here, so two keys cannot both pass the balance check below.
		if err := q.LockBalance(ctx); err != nil {
			return err
		}
		prior, err := q.GetDebitByKey(ctx, key)
		if err == nil {
			if prior.AmountMinor != amountMinor {
				return ErrIdempotencyConflict
			}
			out = Debit{ID: prior.ID, AmountMinor: prior.AmountMinor}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := q.ConsumeDebitFailure(ctx); err == nil {
			unavailable = true // commit the countdown, record no debit
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		balance, err := q.Balance(ctx)
		if err != nil {
			return err
		}
		if balance < amountMinor {
			return ErrInsufficientFunds
		}
		row, err := q.InsertDebit(ctx, db.InsertDebitParams{ID: newID("db_"), IdempotencyKey: key, AmountMinor: amountMinor, Now: s.clock.Now()})
		out, created = Debit{ID: row.ID, AmountMinor: row.AmountMinor}, true
		return err
	})
	if err == nil && unavailable {
		err = ErrBankUnavailable
	}
	return out, created, err
}

// Statement is the report for a UTC business date: the entries recorded on it and the balance after them. A date after
// the last entry reports the balance so far.
func (s *Store) Statement(ctx context.Context, date time.Time) (Statement, error) {
	from := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	before := from.AddDate(0, 0, 1)
	var out Statement
	// One snapshot, so the balance and the entries agree.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		closing, err := q.ClosingBalance(ctx, before)
		if err != nil {
			return err
		}
		rows, err := q.StatementEntries(ctx, db.StatementEntriesParams{FromTime: from, Before: before})
		if err != nil {
			return err
		}
		out = Statement{BusinessDate: from.Format(time.DateOnly), ClosingMinor: closing, Entries: make([]Entry, len(rows))}
		for i, r := range rows {
			out.Entries[i] = Entry{ID: r.ID, Kind: r.Kind, AmountMinor: r.AmountMinor, Ref: r.Ref, CreatedAt: r.CreatedAt.UTC()}
		}
		return nil
	})
	return out, err
}

// Faults reads the switches in force.
func (s *Store) Faults(ctx context.Context) (faults.Faults, error) {
	f, err := s.q.GetFaults(ctx)
	return faults.Faults{SlowMS: f.SlowMs, DuplicateWebhook: f.DuplicateWebhook, DebitFailures: f.DebitFailures}, err
}

// PutFaults replaces the whole set.
func (s *Store) PutFaults(ctx context.Context, f faults.Faults) (faults.Faults, error) {
	got, err := s.q.PutFaults(ctx, db.PutFaultsParams{SlowMs: f.SlowMS, DuplicateWebhook: f.DuplicateWebhook, DebitFailures: f.DebitFailures})
	return faults.Faults{SlowMS: got.SlowMs, DuplicateWebhook: got.DuplicateWebhook, DebitFailures: got.DebitFailures}, err
}
