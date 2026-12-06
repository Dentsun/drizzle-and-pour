package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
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
	if err := checkText("idempotency_key", in.key); err != nil {
		return in, err
	}
	date, err := time.Parse(time.DateOnly, req.GetBusinessDate())
	if err != nil {
		return in, status.Errorf(codes.InvalidArgument, "business_date %q is not YYYY-MM-DD", req.GetBusinessDate())
	}
	in.businessDate = date
	for _, e := range req.GetEntries() {
		if err := checkText("account_code", e.GetAccountCode()); err != nil {
			return in, err
		}
		in.entries = append(in.entries, posting.Entry{
			AccountCode: e.GetAccountCode(),
			Direction:   direction(e.GetDirection()),
			Amount:      money.Amount{Minor: e.GetAmountMinor(), Currency: posting.Currency},
		})
	}
	if len(in.reference.GetFields()) == 0 {
		in.reference = nil // an empty reference is stored as {} and read back as absent, so a replay equals the original
	}
	var reference map[string]any
	if in.reference != nil {
		reference = in.reference.AsMap()
	}
	for key := range reference {
		if strings.HasPrefix(key, reservedReferencePrefix) {
			return in, refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
				"reference keys starting with "+reservedReferencePrefix+" are reserved for the ledger")
		}
	}
	if err := posting.Validate(in.typ, in.entries, reference); err != nil {
		return in, postingRefusal(err)
	}
	if req.GetReverses() != "" {
		id, err := uuid.Parse(req.GetReverses())
		if in.typ != posting.Adjustment || err != nil {
			return in, refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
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
// A repeated idempotency key returns the first request's stored transaction and posts nothing (INV-5),
// whatever the repeat's body says: a request fingerprint is deliberately deferred (design doc section 9).
func (l *Ledger) PostTransaction(ctx context.Context, req *ledgerv1.PostTransactionRequest) (*ledgerv1.PostTransactionResponse, error) {
	in, err := parsePost(req)
	if err != nil {
		return nil, err
	}
	var posted *ledgerv1.Transaction
	err = l.inTx(ctx, "post transaction", func(q *db.Queries, ev *events) error {
		var created bool
		var err error
		posted, created, err = insertPosting(ctx, q, ev, in)
		if err != nil || !created || posting.FundsChecked(in.typ) { // a funds-checked posting cannot leave a customer below zero
			return err
		}
		for _, code := range debitedCustomers(in.entries) {
			if err := reportOverdrawn(ctx, q, ev, posted, code); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.PostTransactionResponse{Transaction: posted}, nil
}

var errReversesRefused = refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
	"reverses names an unknown transaction or one already corrected")

// debitedCustomers lists, once each, the customer accounts the entries debit.
func debitedCustomers(entries []posting.Entry) []string {
	var out []string
	for _, e := range entries {
		if e.Direction == posting.Debit && posting.IsCustomerCode(e.AccountCode) && !slices.Contains(out, e.AccountCode) {
			out = append(out, e.AccountCode)
		}
	}
	return out
}

// insertPosting claims the idempotency key first, then writes the entries and balance changes through q.
// A conflicting insert waits for the transaction holding the key: if that one commits, this request reads
// its result and touches nothing else; if it rolls back, this insert succeeds and this request is the original.
// created is false when the result is the stored one of an earlier request; only a created transaction adds
// its transaction.posted event to ev.
func insertPosting(ctx context.Context, q *db.Queries, ev *events, in postRequest) (*ledgerv1.Transaction, bool, error) {
	reference := []byte("{}")
	if in.reference != nil {
		var err error
		if reference, err = protojson.Marshal(in.reference); err != nil {
			return nil, false, status.Errorf(codes.InvalidArgument, "reference: %v", err)
		}
	}
	inserted, err := q.InsertTransaction(ctx, db.InsertTransactionParams{
		IdempotencyKey: in.key, Type: string(in.typ), BusinessDate: in.businessDate, Reference: reference, Reverses: in.reverses,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		stored, err := storedTransaction(ctx, q, in.key)
		if errors.Is(err, pgx.ErrNoRows) { // the key is free, so the conflict was another request's reversal of the same transaction
			return nil, false, errReversesRefused
		}
		return stored, false, err
	case violates(err, pgForeignKey, constraintReversesFK):
		return nil, false, errReversesRefused
	case err != nil:
		return nil, false, err
	}
	accounts, err := loadAccounts(ctx, q, in.entries)
	if err != nil {
		return nil, false, err
	}
	out := make([]*ledgerv1.Entry, 0, len(in.entries))
	for _, e := range in.entries {
		err := q.InsertEntry(ctx, db.InsertEntryParams{
			TransactionID: inserted.ID, AccountID: accounts[e.AccountCode].ID, Direction: string(e.Direction), AmountMinor: e.Amount.Minor,
		})
		if err != nil {
			return nil, false, err
		}
		out = append(out, entryProto(e.AccountCode, string(e.Direction), e.Amount.Minor))
	}
	if err := applyBalances(ctx, q, in.typ, accounts, in.entries); err != nil {
		return nil, false, err
	}
	posted := transactionProto(db.Transaction{
		ID: inserted.ID, IdempotencyKey: in.key, Type: string(in.typ), BusinessDate: in.businessDate,
		Reverses: in.reverses, CreatedAt: inserted.CreatedAt,
	}, in.reference, out)
	return posted, true, ev.transactionPosted(posted, in.entries, accounts)
}

// storedTransaction rebuilds the response of the request that first claimed key, from the committed rows only.
func storedTransaction(ctx context.Context, q *db.Queries, key string) (*ledgerv1.Transaction, error) {
	tx, err := q.GetTransactionByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEntriesByTransaction(ctx, tx.ID)
	if err != nil {
		return nil, err
	}
	ref, err := referenceFromJSON(tx.Reference)
	if err != nil {
		return nil, err
	}
	entries := make([]*ledgerv1.Entry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, entryProto(r.Code, r.Direction, r.AmountMinor))
	}
	return transactionProto(tx, ref, entries), nil
}

// referenceFromJSON reads a stored reference back; "{}" is an absent one (see parsePost).
func referenceFromJSON(raw []byte) (*structpb.Struct, error) {
	if string(raw) == "{}" {
		return nil, nil
	}
	ref := &structpb.Struct{}
	return ref, protojson.Unmarshal(raw, ref)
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
		accounts[r.Code] = r
	}
	for _, code := range wanted {
		if _, ok := accounts[code]; !ok {
			return nil, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, fmt.Sprintf("no such account %q", code))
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
			return refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS,
				"a customer account would be debited beyond its available funds")
		}
	}
	return nil
}

func entryProto(code, dir string, minor int64) *ledgerv1.Entry {
	d := ledgerv1.Direction_DIRECTION_CREDIT
	if posting.Direction(dir) == posting.Debit {
		d = ledgerv1.Direction_DIRECTION_DEBIT
	}
	return &ledgerv1.Entry{AccountCode: code, Direction: d, AmountMinor: minor}
}

func transactionProto(tx db.Transaction, reference *structpb.Struct, entries []*ledgerv1.Entry) *ledgerv1.Transaction {
	out := &ledgerv1.Transaction{
		Id:             tx.ID.String(),
		IdempotencyKey: tx.IdempotencyKey,
		Type:           tx.Type,
		BusinessDate:   tx.BusinessDate.Format(time.DateOnly),
		Entries:        entries,
		Reference:      reference,
		CreatedAt:      timestamppb.New(tx.CreatedAt),
	}
	if tx.Reverses != nil {
		out.Reverses = tx.Reverses.String()
	}
	return out
}
