package service

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/money"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

type postRequest struct {
	key          string
	typ          posting.Type
	businessDate time.Time
	entries      []posting.Entry
	reference    *structpb.Struct
	reverses     *uuid.UUID
}

func parsePost(req *ledgerv1.PostTransactionRequest) (postRequest, error) {
	in := postRequest{key: req.GetIdempotencyKey(), typ: posting.Type(req.GetType()), reference: req.GetReference()}
	if in.key == "" {
		return in, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	date, err := time.Parse(time.DateOnly, req.GetBusinessDate())
	if err != nil {
		return in, status.Errorf(codes.InvalidArgument, "business_date %q is not YYYY-MM-DD", req.GetBusinessDate())
	}
	in.businessDate = date
	for _, e := range req.GetEntries() {
		in.entries = append(in.entries, posting.Entry{
			AccountCode: e.GetAccountCode(),
			Direction:   direction(e.GetDirection()),
			Amount:      money.Amount{Minor: e.GetAmountMinor(), Currency: posting.Currency},
		})
	}
	var reference map[string]any
	if in.reference != nil {
		reference = in.reference.AsMap()
	}
	if err := posting.Validate(in.typ, in.entries, reference); err != nil {
		return in, postingRefusal(err)
	}
	if req.GetReverses() != "" {
		id, err := uuid.Parse(req.GetReverses())
		if in.typ != posting.Adjustment || err != nil {
			return in, refusal(codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING,
				"reverses is allowed on an adjustment only, and must be a transaction ID")
		}
		in.reverses = &id
	}
	return in, nil
}

func direction(d ledgerv1.Direction) posting.Direction {
	switch d {
	case ledgerv1.Direction_DIRECTION_DEBIT:
		return posting.Debit
	case ledgerv1.Direction_DIRECTION_CREDIT:
		return posting.Credit
	default:
		return ""
	}
}

// PostTransaction posts balanced entries in one database transaction: the transaction row, its entries
// and the balance changes commit together, and the commit-time trigger re-checks the balance (INV-1).
// A repeated idempotency key returns AlreadyExists until step 1.2 returns the stored result.
func (l *Ledger) PostTransaction(ctx context.Context, req *ledgerv1.PostTransactionRequest) (*ledgerv1.PostTransactionResponse, error) {
	in, err := parsePost(req)
	if err != nil {
		return nil, err
	}
	var created db.InsertTransactionRow
	err = l.inTx(ctx, "post transaction", func(q *db.Queries) error {
		var err error
		created, err = insertPosting(ctx, q, in)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.PostTransactionResponse{Transaction: transactionProto(in, created)}, nil
}

// insertPosting writes the transaction, its entries and the balance changes through q.
func insertPosting(ctx context.Context, q *db.Queries, in postRequest) (db.InsertTransactionRow, error) {
	accounts, err := loadAccounts(ctx, q, in.entries)
	if err != nil {
		return db.InsertTransactionRow{}, err
	}
	reference := []byte("{}")
	if in.reference != nil {
		if reference, err = protojson.Marshal(in.reference); err != nil {
			return db.InsertTransactionRow{}, status.Errorf(codes.InvalidArgument, "reference: %v", err)
		}
	}
	created, err := q.InsertTransaction(ctx, db.InsertTransactionParams{
		IdempotencyKey: in.key, Type: string(in.typ), BusinessDate: in.businessDate, Reference: reference, Reverses: in.reverses,
	})
	switch {
	case violates(err, pgUniqueViolation, constraintIdempotencyKey):
		return created, status.Errorf(codes.AlreadyExists, "transaction %q already posted", in.key)
	case violates(err, pgUniqueViolation, constraintReverses), violates(err, pgForeignKey, constraintReversesFK):
		return created, refusal(codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING,
			"reverses names an unknown transaction or one already corrected")
	case err != nil:
		return created, err
	}
	for _, e := range in.entries {
		err := q.InsertEntry(ctx, db.InsertEntryParams{
			TransactionID: created.ID, AccountID: accounts[e.AccountCode].ID, Direction: string(e.Direction), AmountMinor: e.Amount.Minor,
		})
		if err != nil {
			return created, err
		}
	}
	return created, applyBalances(ctx, q, in.typ, accounts, in.entries)
}

func loadAccounts(ctx context.Context, q *db.Queries, entries []posting.Entry) (map[string]db.GetAccountsByCodesRow, error) {
	codeSet := map[string]struct{}{}
	for _, e := range entries {
		codeSet[e.AccountCode] = struct{}{}
	}
	wanted := make([]string, 0, len(codeSet))
	for code := range codeSet {
		wanted = append(wanted, code)
	}
	rows, err := q.GetAccountsByCodes(ctx, wanted)
	if err != nil {
		return nil, err
	}
	accounts := make(map[string]db.GetAccountsByCodesRow, len(rows))
	for _, r := range rows {
		if r.Currency != posting.Currency {
			return nil, refusal(codes.InvalidArgument, ledgerv1.Reason_REASON_INVALID_POSTING,
				fmt.Sprintf("account %s is in %s, the entries are in %s", r.Code, r.Currency, posting.Currency))
		}
		accounts[r.Code] = r
	}
	for _, code := range wanted {
		if _, ok := accounts[code]; !ok {
			return nil, refusal(codes.NotFound, ledgerv1.Reason_REASON_ACCOUNT_NOT_FOUND, fmt.Sprintf("no such account %q", code))
		}
	}
	return accounts, nil
}

// applyBalances is the one place posted balances change. It sums the entries into one signed change per
// account, then applies them in ascending account-ID order, so two postings cannot deadlock. When the type
// is funds-checked, each customer's debits must fit within available funds in the same UPDATE that applies
// them; zero rows updated means INSUFFICIENT_FUNDS and the caller's transaction rolls back.
func applyBalances(ctx context.Context, q *db.Queries, t posting.Type, accounts map[string]db.GetAccountsByCodesRow, entries []posting.Entry) error {
	type change struct{ delta, customerDebits int64 }
	changes := map[uuid.UUID]*change{}
	for _, e := range entries {
		acct := accounts[e.AccountCode]
		ch := changes[acct.ID]
		if ch == nil {
			ch = &change{}
			changes[acct.ID] = ch
		}
		ch.delta += posting.Delta(acct.Kind, e.Direction, e.Amount.Minor)
		if e.Direction == posting.Debit && posting.IsCustomerCode(acct.Code) {
			ch.customerDebits += e.Amount.Minor
		}
	}
	ids := make([]uuid.UUID, 0, len(changes))
	for id := range changes {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	for _, id := range ids {
		ch := changes[id]
		var minAvailable int64
		if posting.FundsChecked(t) {
			minAvailable = ch.customerDebits
		}
		n, err := q.ApplyPostedDelta(ctx, db.ApplyPostedDeltaParams{Delta: ch.delta, AccountID: id, MinAvailable: minAvailable})
		if err != nil {
			return err
		}
		if n == 0 {
			return refusal(codes.FailedPrecondition, ledgerv1.Reason_REASON_INSUFFICIENT_FUNDS,
				"a customer account would be debited beyond its available funds")
		}
	}
	return nil
}

func transactionProto(in postRequest, created db.InsertTransactionRow) *ledgerv1.Transaction {
	out := &ledgerv1.Transaction{
		Id:             created.ID.String(),
		IdempotencyKey: in.key,
		Type:           string(in.typ),
		BusinessDate:   in.businessDate.Format(time.DateOnly),
		Reference:      in.reference,
		CreatedAt:      timestamppb.New(created.CreatedAt),
	}
	if in.reverses != nil {
		out.Reverses = in.reverses.String()
	}
	for _, e := range in.entries {
		d := ledgerv1.Direction_DIRECTION_CREDIT
		if e.Direction == posting.Debit {
			d = ledgerv1.Direction_DIRECTION_DEBIT
		}
		out.Entries = append(out.Entries, &ledgerv1.Entry{AccountCode: e.AccountCode, Direction: d, AmountMinor: e.Amount.Minor})
	}
	return out
}
