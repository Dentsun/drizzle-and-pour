package service

import (
	"context"
	"errors"
	"math/big"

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

// pageParams validates a keyset page request. The page_token is the last ID served; limit 0 means the default and
// a limit above the maximum is clamped. Rows are fetched one past the size, so the caller knows if another page exists.
func pageParams(limit int32, token string) (size int32, after uuid.UUID, err error) {
	switch {
	case limit < 0:
		return 0, after, status.Error(codes.InvalidArgument, "limit must not be negative")
	case limit == 0:
		size = defaultPageSize
	default:
		size = min(limit, maxPageSize)
	}
	if token != "" {
		if after, err = uuid.Parse(token); err != nil {
			return 0, after, status.Error(codes.InvalidArgument, "page_token is not one this service issued")
		}
	}
	return size, after, nil
}

// ListTransactions pages transactions by ascending ID (time-ordered under uuidv7), keyset style, with their entries.
// A row that commits after the page that would have held it was served is not revisited: the contract is that every
// row committed before paging started is served exactly once.
func (l *Ledger) ListTransactions(ctx context.Context, req *ledgerv1.ListTransactionsRequest) (*ledgerv1.ListTransactionsResponse, error) {
	size, after, err := pageParams(req.GetLimit(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ListTransactionsResponse{}
	err = l.readTx(ctx, "list transactions", func(q *db.Queries) error {
		rows, err := q.ListTransactionsAfter(ctx, db.ListTransactionsAfterParams{After: after, PageSize: size + 1})
		if err != nil {
			return err
		}
		if len(rows) > int(size) {
			rows = rows[:size]
			resp.NextPageToken = rows[size-1].ID.String()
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

// ListHolds pages holds by ascending ID, keyset style. Tombstones (holds a release created before its authorization
// arrived) are listed too, on the suspense account with status reversed.
func (l *Ledger) ListHolds(ctx context.Context, req *ledgerv1.ListHoldsRequest) (*ledgerv1.ListHoldsResponse, error) {
	size, after, err := pageParams(req.GetLimit(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ListHoldsResponse{}
	err = l.readTx(ctx, "list holds", func(q *db.Queries) error {
		rows, err := q.ListHoldsAfter(ctx, db.ListHoldsAfterParams{After: after, PageSize: size + 1})
		if err != nil {
			return err
		}
		if len(rows) > int(size) {
			rows = rows[:size]
			resp.NextPageToken = rows[size-1].ID.String()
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
