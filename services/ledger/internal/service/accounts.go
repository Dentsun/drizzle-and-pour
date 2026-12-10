package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// CreateAccount creates a customer account or an agent sub-account and its balance row. Any other code, including
// a system code, an unknown prefix or a malformed sub-account code, is refused with REASON_INVALID_POSTING: there is
// no closer Reason, and a typo must never create a phantom system account. The code is the idempotency key (INV-5): a repeat returns the
// existing account and creates no second balance row.
func (l *Ledger) CreateAccount(ctx context.Context, req *ledgerv1.CreateAccountRequest) (*ledgerv1.CreateAccountResponse, error) {
	if !posting.IsAccountCode(req.GetCode()) {
		return nil, refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
			"only customer:<id> and customer:<id>:agent:<agent> accounts can be created (each part non-empty, without ':' or spaces); system accounts are seeded by the migration")
	}
	if err := checkText("code", req.GetCode()); err != nil {
		return nil, err
	}
	var account db.CreateAccountRow
	err := l.inTx(ctx, "create account", func(q *db.Queries, _ *events) error {
		var err error
		account, err = q.CreateAccount(ctx, db.CreateAccountParams{Code: req.GetCode(), Kind: posting.KindLiability})
		if errors.Is(err, pgx.ErrNoRows) {
			existing, err := q.GetAccountByCode(ctx, req.GetCode())
			account = db.CreateAccountRow(existing)
			return err
		}
		if err != nil {
			return err
		}
		return q.CreateBalance(ctx, account.ID)
	})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.CreateAccountResponse{Account: &ledgerv1.Account{
		Id: account.ID.String(), Code: account.Code, Kind: account.Kind, Currency: account.Currency,
	}}, nil
}

// GetBalance returns the stored posted and held balance of one account, addressed by ID or code.
// Available is posted minus held and is not clamped: a clearing can take it below zero. With as_of the posted balance
// is rebuilt from the entries of transactions created at or before it, and held is 0 because holds keep no history.
func (l *Ledger) GetBalance(ctx context.Context, req *ledgerv1.GetBalanceRequest) (*ledgerv1.GetBalanceResponse, error) {
	id, code, err := accountRef(req)
	if err != nil {
		return nil, err
	}
	if req.GetAsOf() != nil {
		return l.balanceAsOf(ctx, id, code, req.GetAsOf())
	}
	q := db.New(l.pool)
	var row db.GetBalanceByIDRow
	if code != "" {
		var byCode db.GetBalanceByCodeRow
		byCode, err = q.GetBalanceByCode(ctx, code)
		row = db.GetBalanceByIDRow(byCode)
	} else {
		row, err = q.GetBalanceByID(ctx, id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	if err != nil {
		return nil, failed("get balance", err)
	}
	return &ledgerv1.GetBalanceResponse{Balance: balanceProto(row.ID, row.Code, row.Currency, row.PostedMinor, row.HeldMinor)}, nil
}

// SummarizeCustomer returns a customer's main account balance and the sums of posted and held over the main account and
// every agent sub-account (customer:<id>:agent:<agent>), read in one statement so the figures agree with each other.
// Only a main account code is accepted. Closed sub-accounts are counted and summed: they hold nothing.
func (l *Ledger) SummarizeCustomer(ctx context.Context, req *ledgerv1.SummarizeCustomerRequest) (*ledgerv1.SummarizeCustomerResponse, error) {
	if !posting.IsMainCode(req.GetAccountCode()) {
		return nil, status.Error(codes.InvalidArgument, "account_code must be a main account, customer:<id>")
	}
	if err := checkText("account_code", req.GetAccountCode()); err != nil {
		return nil, err
	}
	row, err := db.New(l.pool).SummarizeCustomer(ctx, req.GetAccountCode())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	if err != nil {
		return nil, failed("summarize customer", err)
	}
	if row.OtherCurrencyCount != 0 {
		return nil, status.Error(codes.FailedPrecondition, "the customer's accounts are in more than one currency")
	}
	return &ledgerv1.SummarizeCustomerResponse{
		Currency: row.Currency, Main: balanceProto(row.ID, row.Code, row.Currency, row.PostedMinor, row.HeldMinor),
		TotalPostedMinor: row.TotalPostedMinor, TotalHeldMinor: row.TotalHeldMinor, SubaccountCount: row.SubaccountCount,
	}, nil
}

// accountRef validates the request's account selector and returns the ID, or the code when it was selected by code.
func accountRef(req *ledgerv1.GetBalanceRequest) (id uuid.UUID, code string, err error) {
	switch a := req.GetAccount().(type) {
	case *ledgerv1.GetBalanceRequest_AccountId:
		if id, err = uuid.Parse(a.AccountId); err != nil {
			return id, "", status.Errorf(codes.InvalidArgument, "account_id %q is not a UUID", a.AccountId)
		}
		return id, "", nil
	case *ledgerv1.GetBalanceRequest_AccountCode:
		return id, a.AccountCode, checkText("account_code", a.AccountCode)
	default:
		return id, "", status.Error(codes.InvalidArgument, "set account_id or account_code")
	}
}

func balanceProto(id uuid.UUID, code, currency string, posted, held int64) *ledgerv1.Balance {
	return &ledgerv1.Balance{
		AccountId: id.String(), AccountCode: code, Currency: currency,
		PostedMinor: posted, HeldMinor: held, AvailableMinor: posted - held,
	}
}
