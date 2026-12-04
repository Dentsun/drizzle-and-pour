// Package replay rebuilds what the ledger stores in summary form from the facts behind it, and reports every place
// the two disagree: balances from entries, holds from hold_events and hold rows, and the two money invariants
// (INV-1 and INV-2) read back from committed rows.
package replay

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// The Check of each Mismatch.
const (
	// UnbalancedTransaction is INV-1: a committed transaction whose debits differ from its credits, or with under two entries.
	UnbalancedTransaction = "unbalanced_transaction"
	// TrialBalance is INV-2: stored debit-normal and credit-normal balances differ. Stored is the debit-normal total, Rebuilt the credit-normal one.
	TrialBalance = "trial_balance"
	// PostedMinor: balances.posted_minor differs from the sum of the account's entries.
	PostedMinor = "posted_minor"
	// MissingBalance: an account with no balances row.
	MissingBalance = "missing_balance"
	// AccountHeld: balances.held_minor differs from the sum of the account's active holds.
	AccountHeld = "account_held_minor"
	// HoldHeld: a hold's held_minor differs from what its hold_events allow.
	HoldHeld = "hold_held_minor"
	// HoldCaptured: a hold's captured_minor differs from the sum of its capture events.
	HoldCaptured = "hold_captured_minor"
)

// Mismatch is one disagreement. Stored is what the ledger holds, Rebuilt what the facts say; for a hold with
// partial captures Rebuilt is an upper bound, because the capture events do not record how much each one released.
type Mismatch struct {
	Check   string
	Subject string
	Stored  int64
	Rebuilt int64
}

func (m Mismatch) String() string {
	return fmt.Sprintf("%s %s: stored %d, rebuilt %d", m.Check, m.Subject, m.Stored, m.Rebuilt)
}

// Report is the result of one Check.
type Report struct{ Mismatches []Mismatch }

// OK is true when nothing disagrees.
func (r Report) OK() bool { return len(r.Mismatches) == 0 }

// Check reads the whole ledger in one REPEATABLE READ, READ ONLY transaction, so every comparison sees the same
// snapshot even while calls commit, and returns every mismatch. The error is for a failed read, never for a mismatch.
//
// shortcut: it scans every entry and hold event, so a check takes time linear in the ledger's size,
// upgrade: rebuild from a checkpointed balance and the entries after it once a check outgrows its interval.
func Check(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)

	var r Report
	unbalanced, err := q.UnbalancedTransactions(ctx)
	if err != nil {
		return Report{}, err
	}
	for _, u := range unbalanced {
		r.add(UnbalancedTransaction, u.ID.String(), u.DebitMinor, u.CreditMinor)
	}
	if err := checkAccounts(ctx, q, &r); err != nil {
		return Report{}, err
	}
	return r, checkHolds(ctx, q, &r)
}

func (r *Report) add(check, subject string, stored, rebuilt int64) {
	r.Mismatches = append(r.Mismatches, Mismatch{Check: check, Subject: subject, Stored: stored, Rebuilt: rebuilt})
}

func checkAccounts(ctx context.Context, q *db.Queries, r *Report) error {
	accounts, err := q.ListAccountsWithBalances(ctx)
	if err != nil {
		return err
	}
	sums, err := q.SumEntriesByAccount(ctx, db.SumEntriesByAccountParams{})
	if err != nil {
		return err
	}
	kinds := make(map[uuid.UUID]string, len(accounts))
	for _, a := range accounts {
		kinds[a.ID] = a.Kind
	}
	rebuilt := make(map[uuid.UUID]int64, len(accounts))
	for _, s := range sums {
		rebuilt[s.AccountID] += posting.Delta(kinds[s.AccountID], posting.Direction(s.Direction), s.TotalMinor)
	}
	var debitNormal, creditNormal int64
	for _, a := range accounts {
		switch {
		case !a.HasBalance:
			r.add(MissingBalance, a.Code, 0, rebuilt[a.ID])
			continue
		case a.PostedMinor != rebuilt[a.ID]:
			r.add(PostedMinor, a.Code, a.PostedMinor, rebuilt[a.ID])
		}
		if a.Kind == posting.KindAsset || a.Kind == posting.KindExpense {
			debitNormal += a.PostedMinor
		} else {
			creditNormal += a.PostedMinor
		}
	}
	if debitNormal != creditNormal {
		r.add(TrialBalance, "trial_balance", debitNormal, creditNormal)
	}
	return nil
}

func checkHolds(ctx context.Context, q *db.Queries, r *Report) error {
	holds, err := q.ReplayHolds(ctx)
	if err != nil {
		return err
	}
	accounts, err := q.ListAccountsWithBalances(ctx)
	if err != nil {
		return err
	}
	activeHeld := map[uuid.UUID]int64{}
	for _, h := range holds {
		if h.Status == "active" {
			activeHeld[h.AccountID] += h.HeldMinor
		}
		// Placed and incremented amounts, less what releases took back. Partial captures release an amount the
		// events do not record, so with captures the sum is only a ceiling.
		allowed := h.AddedMinor - h.ReversedMinor
		switch {
		case h.Status != "active" && h.HeldMinor != 0:
			r.add(HoldHeld, h.LifecycleID, h.HeldMinor, 0)
		case h.Status == "active" && h.CaptureCount == 0 && h.HeldMinor != allowed,
			h.Status == "active" && h.HeldMinor > allowed:
			r.add(HoldHeld, h.LifecycleID, h.HeldMinor, allowed)
		}
		if h.CapturedMinor != h.CapturedEventMinor {
			r.add(HoldCaptured, h.LifecycleID, h.CapturedMinor, h.CapturedEventMinor)
		}
	}
	for _, a := range accounts {
		if a.HasBalance && a.HeldMinor != activeHeld[a.ID] {
			r.add(AccountHeld, a.Code, a.HeldMinor, activeHeld[a.ID])
		}
	}
	return nil
}
