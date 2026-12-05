package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// CreateAccount creates a customer account and its balance row. Any other code, including a system code
// or an unknown prefix, is refused with REASON_INVALID_POSTING: there is no closer Reason, and a typo must
// never create a phantom system account. The code is the idempotency key (INV-5): a repeat returns the
// existing account and creates no second balance row.
func (l *Ledger) CreateAccount(ctx context.Context, req *ledgerv1.CreateAccountRequest) (*ledgerv1.CreateAccountResponse, error) {
	if !posting.IsCustomerCode(req.GetCode()) {
		return nil, refusal(codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING,
			"only customer:<id> accounts can be created; system accounts are seeded by the migration")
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
// Available is posted minus held and is not clamped: a clearing can take it below zero. A request with as_of is Unimplemented until step 1.5.
func (l *Ledger) GetBalance(ctx context.Context, req *ledgerv1.GetBalanceRequest) (*ledgerv1.GetBalanceResponse, error) {
	if req.GetAsOf() != nil {
		return nil, status.Error(codes.Unimplemented, "GetBalance as_of is built in M1 step 1.5")
	}
	q := db.New(l.pool)
	var row db.GetBalanceByIDRow
	var err error
	switch a := req.GetAccount().(type) {
	case *ledgerv1.GetBalanceRequest_AccountId:
		var id uuid.UUID
		if id, err = uuid.Parse(a.AccountId); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "account_id %q is not a UUID", a.AccountId)
		}
		row, err = q.GetBalanceByID(ctx, id)
	case *ledgerv1.GetBalanceRequest_AccountCode:
		if err := checkText("account_code", a.AccountCode); err != nil {
			return nil, err
		}
		var byCode db.GetBalanceByCodeRow
		byCode, err = q.GetBalanceByCode(ctx, a.AccountCode)
		row = db.GetBalanceByIDRow(byCode)
	default:
		return nil, status.Error(codes.InvalidArgument, "set account_id or account_code")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusal(codes.NotFound, ledgerv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	if err != nil {
		return nil, failed("get balance", err)
	}
	return &ledgerv1.GetBalanceResponse{Balance: &ledgerv1.Balance{
		AccountId:      row.ID.String(),
		AccountCode:    row.Code,
		Currency:       row.Currency,
		PostedMinor:    row.PostedMinor,
		HeldMinor:      row.HeldMinor,
		AvailableMinor: row.PostedMinor - row.HeldMinor,
	}}, nil
}
