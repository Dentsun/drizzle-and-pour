package service

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// Page sizes of ListTransactions and ListHolds.
const (
	defaultPageSize = 50
	maxPageSize     = 200
)

// readTx runs fn in one REPEATABLE READ, READ ONLY transaction, so every statement of a multi-query read sees the
// same snapshot and a read can never write.
func (l *Ledger) readTx(ctx context.Context, op string, fn func(q *db.Queries) error) error {
	tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return failed(op, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(db.New(tx)); err != nil {
		return failed(op, err)
	}
	return nil
}

// checkAsOf refuses an as_of that is malformed or later than the database's clock.
func checkAsOf(ctx context.Context, q *db.Queries, as *timestamppb.Timestamp) error {
	if err := as.CheckValid(); err != nil {
		return status.Errorf(codes.InvalidArgument, "as_of: %v", err)
	}
	future, err := q.IsFuture(ctx, as.AsTime())
	if err != nil {
		return err
	}
	if future {
		return status.Error(codes.InvalidArgument, "as_of is in the future")
	}
	return nil
}

func asOfParam(as *timestamppb.Timestamp) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: as.AsTime(), Valid: as != nil}
}

// rebuiltPosted folds debit and credit totals into one signed posted balance per account, in the account's normal direction.
func rebuiltPosted(rows []db.SumEntriesByAccountRow, kinds map[uuid.UUID]string) map[uuid.UUID]int64 {
	posted := make(map[uuid.UUID]int64, len(kinds))
	for _, r := range rows {
		posted[r.AccountID] += posting.Delta(kinds[r.AccountID], posting.Direction(r.Direction), r.TotalMinor)
	}
	return posted
}

func (l *Ledger) balanceAsOf(ctx context.Context, id uuid.UUID, code string, as *timestamppb.Timestamp) (*ledgerv1.GetBalanceResponse, error) {
	var balance *ledgerv1.Balance
	err := l.readTx(ctx, "get balance", func(q *db.Queries) error {
		if err := checkAsOf(ctx, q, as); err != nil {
			return err
		}
		var acct db.GetAccountByIDRow
		var err error
		if code != "" {
			var byCode db.GetAccountByCodeRow
			byCode, err = q.GetAccountByCode(ctx, code)
			acct = db.GetAccountByIDRow(byCode)
		} else {
			acct, err = q.GetAccountByID(ctx, id)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
		}
		if err != nil {
			return err
		}
		sums, err := q.SumEntriesByAccount(ctx, db.SumEntriesByAccountParams{AsOf: asOfParam(as), AccountID: &acct.ID})
		if err != nil {
			return err
		}
		balance = balanceProto(acct.ID, acct.Code, acct.Currency, rebuiltPosted(sums, map[uuid.UUID]string{acct.ID: acct.Kind})[acct.ID], 0)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.GetBalanceResponse{Balance: balance}, nil
}

// TrialBalance totals the posted balances of debit-normal (asset, expense) and credit-normal accounts. They are
// equal whenever the books balance (INV-2). Without as_of it reads the stored balances, with their held amounts;
// with as_of it rebuilds posted balances from entries, held is 0, and a time later than the database's clock is refused.
func (l *Ledger) TrialBalance(ctx context.Context, req *ledgerv1.TrialBalanceRequest) (*ledgerv1.TrialBalanceResponse, error) {
	var accounts []trialAccount
	err := l.readTx(ctx, "trial balance", func(q *db.Queries) error {
		var err error
		accounts, err = trialAccounts(ctx, q, req.GetAsOf())
		return err
	})
	if err != nil {
		return nil, err
	}
	// Big integers: totals near the int64 limits must not wrap into a false verdict.
	debitNormal, creditNormal := new(big.Int), new(big.Int)
	resp := &ledgerv1.TrialBalanceResponse{}
	for _, a := range accounts {
		side := creditNormal
		if a.kind == posting.KindAsset || a.kind == posting.KindExpense {
			side = debitNormal
		}
		side.Add(side, big.NewInt(a.balance.PostedMinor))
		resp.Accounts = append(resp.Accounts, a.balance)
	}
	if !debitNormal.IsInt64() || !creditNormal.IsInt64() {
		return nil, status.Error(codes.FailedPrecondition, "a trial balance total does not fit in int64")
	}
	resp.DebitNormalMinor, resp.CreditNormalMinor = debitNormal.Int64(), creditNormal.Int64()
	resp.Balanced = debitNormal.Cmp(creditNormal) == 0
	return resp, nil
}

type trialAccount struct {
	kind    string
	balance *ledgerv1.Balance
}

func trialAccounts(ctx context.Context, q *db.Queries, as *timestamppb.Timestamp) ([]trialAccount, error) {
	var out []trialAccount
	if as == nil {
		rows, err := q.ListAccountsWithBalances(ctx)
		for _, r := range rows {
			if !r.HasBalance {
				continue // replay.Check reports it as missing_balance; the books are not summed over a made-up zero
			}
			out = append(out, trialAccount{r.Kind, balanceProto(r.ID, r.Code, r.Currency, r.PostedMinor, r.HeldMinor)})
		}
		return out, err
	}
	if err := checkAsOf(ctx, q, as); err != nil {
		return nil, err
	}
	accounts, err := q.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	sums, err := q.SumEntriesByAccount(ctx, db.SumEntriesByAccountParams{AsOf: asOfParam(as)})
	if err != nil {
		return nil, err
	}
	// created_at is a transaction's start time, so a posting can start before its account's creating transaction and
	// still commit after it: an account is listed if it existed by as_of or if entries up to as_of name it.
	hasEntries := make(map[uuid.UUID]bool, len(sums))
	for _, s := range sums {
		hasEntries[s.AccountID] = true
	}
	kinds := make(map[uuid.UUID]string, len(accounts))
	var listed []db.Account
	for _, a := range accounts {
		if !a.CreatedAt.After(as.AsTime()) || hasEntries[a.ID] {
			kinds[a.ID] = a.Kind
			listed = append(listed, a)
		}
	}
	posted := rebuiltPosted(sums, kinds)
	for _, a := range listed {
		out = append(out, trialAccount{a.Kind, balanceProto(a.ID, a.Code, a.Currency, posted[a.ID], 0)})
	}
	return out, nil
}

// maxUUID starts a newest-first listing: every ID sorts below it.
var maxUUID = uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")

// pageRequest is a validated keyset page request: rows are fetched one past size, so the caller knows if another page exists.
type pageRequest struct {
	size        int32
	cursor      uuid.UUID // the last ID served, or the start of the listing
	account     *uuid.UUID
	newestFirst bool
}

// pageParams validates a keyset page request. The page_token is the last ID served; limit 0 means the default and
// a limit above the maximum is clamped. An empty accountID lists every account.
func pageParams(limit int32, token, accountID string, newestFirst bool) (pageRequest, error) {
	p := pageRequest{newestFirst: newestFirst}
	switch {
	case limit < 0:
		return p, status.Error(codes.InvalidArgument, "limit must not be negative")
	case limit == 0:
		p.size = defaultPageSize
	default:
		p.size = min(limit, maxPageSize)
	}
	if newestFirst {
		p.cursor = maxUUID
	}
	if token != "" {
		var err error
		if p.cursor, err = uuid.Parse(token); err != nil {
			return p, status.Error(codes.InvalidArgument, "page_token is not one this service issued")
		}
	}
	if accountID != "" {
		id, err := uuid.Parse(accountID)
		if err != nil {
			return p, status.Errorf(codes.InvalidArgument, "account_id %q is not a UUID", accountID)
		}
		p.account = &id
	}
	return p, nil
}

// dateRange validates the from and to business dates of a ListTransactions request. An empty date is no bound.
func dateRange(from, to string) (f, t pgtype.Date, err error) {
	for _, d := range []struct {
		name, text string
		into       *pgtype.Date
	}{{"from", from, &f}, {"to", to, &t}} {
		if d.text == "" {
			continue
		}
		day, perr := time.Parse(time.DateOnly, d.text)
		if perr != nil {
			return f, t, status.Errorf(codes.InvalidArgument, "%s %q is not YYYY-MM-DD", d.name, d.text)
		}
		*d.into = pgtype.Date{Time: day, Valid: true}
	}
	if f.Valid && t.Valid && f.Time.After(t.Time) {
		return f, t, status.Error(codes.InvalidArgument, "from is after to")
	}
	return f, t, nil
}

// ListTransactions pages transactions by ID (time-ordered under uuidv7), keyset style, with their entries: ascending,
// or newest first, optionally only those with an entry on one account (ADR 0041) and only those whose business date is
// within from and to, both included (ADR 0112).
// A row that commits after the page that would have held it was served is not revisited: the contract is that every
// row committed before paging started is served exactly once.
func (l *Ledger) ListTransactions(ctx context.Context, req *ledgerv1.ListTransactionsRequest) (*ledgerv1.ListTransactionsResponse, error) {
	p, err := pageParams(req.GetLimit(), req.GetPageToken(), req.GetAccountId(), req.GetNewestFirst())
	if err != nil {
		return nil, err
	}
	from, to, err := dateRange(req.GetFrom(), req.GetTo())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ListTransactionsResponse{}
	err = l.readTx(ctx, "list transactions", func(q *db.Queries) error {
		var rows []db.Transaction
		var err error
		switch {
		case p.account != nil && p.newestFirst:
			rows, err = q.ListAccountTransactionsBefore(ctx, db.ListAccountTransactionsBeforeParams{AccountID: *p.account, Before: p.cursor, FromDate: from, ToDate: to, PageSize: p.size + 1})
		case p.account != nil:
			rows, err = q.ListAccountTransactionsAfter(ctx, db.ListAccountTransactionsAfterParams{AccountID: *p.account, After: p.cursor, FromDate: from, ToDate: to, PageSize: p.size + 1})
		case p.newestFirst:
			rows, err = q.ListTransactionsBefore(ctx, db.ListTransactionsBeforeParams{Before: p.cursor, FromDate: from, ToDate: to, PageSize: p.size + 1})
		default:
			rows, err = q.ListTransactionsAfter(ctx, db.ListTransactionsAfterParams{After: p.cursor, FromDate: from, ToDate: to, PageSize: p.size + 1})
		}
		if err != nil {
			return err
		}
		if len(rows) > int(p.size) {
			rows = rows[:p.size]
			resp.NextPageToken = rows[p.size-1].ID.String()
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		entryRows, err := q.ListEntriesByTransactions(ctx, ids)
		if err != nil {
			return err
		}
		entries := map[uuid.UUID][]*ledgerv1.Entry{}
		for _, e := range entryRows {
			entries[e.TransactionID] = append(entries[e.TransactionID], entryProto(e.Code, e.Direction, e.AmountMinor))
		}
		for _, r := range rows {
			ref, err := referenceFromJSON(r.Reference)
			if err != nil {
				return err
			}
			resp.Transactions = append(resp.Transactions, transactionProto(r, ref, entries[r.ID]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// holdStatusFilter turns the request status into the stored name; an invalid Text means every status.
func holdStatusFilter(s ledgerv1.HoldStatus) (pgtype.Text, error) {
	var name string
	switch s {
	case ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED:
		return pgtype.Text{}, nil
	case ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE:
		name = holdActive
	case ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED:
		name = holdCaptured
	case ledgerv1.HoldStatus_HOLD_STATUS_REVERSED:
		name = holdReversed
	case ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED:
		name = holdExpired
	default:
		return pgtype.Text{}, status.Errorf(codes.InvalidArgument, "unknown hold status %d", s)
	}
	return pgtype.Text{String: name, Valid: true}, nil
}

// holdOfLifecycle is ListHolds for one payment: its hold, or an empty list when it has none. The other filters make no
// sense next to it, so they are refused rather than ignored.
func (l *Ledger) holdOfLifecycle(ctx context.Context, req *ledgerv1.ListHoldsRequest) (*ledgerv1.ListHoldsResponse, error) {
	if req.GetAccountId() != "" || req.GetPageToken() != "" || req.GetStatus() != ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "lifecycle_id cannot be combined with account_id, status or page_token")
	}
	resp := &ledgerv1.ListHoldsResponse{}
	err := l.readTx(ctx, "get hold by lifecycle", func(q *db.Queries) error {
		h, err := q.GetHoldByLifecycle(ctx, req.GetLifecycleId())
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		resp.Holds = append(resp.Holds, holdProto(h))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// ListHolds pages holds by ID, keyset style, ascending or newest first, optionally only one account's or one status
// (ADR 0041). Tombstones (holds a release created before its authorization arrived) are listed too, on the suspense
// account with status reversed.
func (l *Ledger) ListHolds(ctx context.Context, req *ledgerv1.ListHoldsRequest) (*ledgerv1.ListHoldsResponse, error) {
	if req.GetLifecycleId() != "" {
		return l.holdOfLifecycle(ctx, req)
	}
	p, err := pageParams(req.GetLimit(), req.GetPageToken(), req.GetAccountId(), req.GetNewestFirst())
	if err != nil {
		return nil, err
	}
	holdStatus, err := holdStatusFilter(req.GetStatus())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ListHoldsResponse{}
	err = l.readTx(ctx, "list holds", func(q *db.Queries) error {
		var rows []db.Hold
		var err error
		switch {
		case p.account != nil && p.newestFirst:
			rows, err = q.ListAccountHoldsBefore(ctx, db.ListAccountHoldsBeforeParams{AccountID: *p.account, Before: p.cursor, Status: holdStatus, PageSize: p.size + 1})
		case p.account != nil:
			rows, err = q.ListAccountHoldsAfter(ctx, db.ListAccountHoldsAfterParams{AccountID: *p.account, After: p.cursor, Status: holdStatus, PageSize: p.size + 1})
		case p.newestFirst:
			rows, err = q.ListHoldsBefore(ctx, db.ListHoldsBeforeParams{Before: p.cursor, Status: holdStatus, PageSize: p.size + 1})
		default:
			rows, err = q.ListHoldsAfter(ctx, db.ListHoldsAfterParams{After: p.cursor, Status: holdStatus, PageSize: p.size + 1})
		}
		if err != nil {
			return err
		}
		if len(rows) > int(p.size) {
			rows = rows[:p.size]
			resp.NextPageToken = rows[p.size-1].ID.String()
		}
		for _, r := range rows {
			resp.Holds = append(resp.Holds, holdProto(r))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}
