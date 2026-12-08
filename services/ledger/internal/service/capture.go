package service

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/money"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// Facts the ledger itself decides about a capture are stored in the clearing transaction's reference under
// keys with this prefix (transactions are insert-only, so they must be known at insert). PostTransaction
// refuses the prefix, so a stored value is always the ledger's own.
const (
	reservedReferencePrefix = "ledger_"
	refLifecycleID          = "lifecycle_id"
	refMatchKind            = reservedReferencePrefix + "match_kind"
	refOverdrawn            = reservedReferencePrefix + "overdrawn"
)

var matchKinds = map[string]ledgerv1.MatchKind{
	"matched":    ledgerv1.MatchKind_MATCH_KIND_MATCHED,
	"late":       ledgerv1.MatchKind_MATCH_KIND_LATE,
	"force_post": ledgerv1.MatchKind_MATCH_KIND_FORCE_POST,
}

var errAccountMismatch = refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
	"account_id is not the account the hold was placed on")

type captureRequest struct {
	key, lifecycleID    string
	accountID           uuid.UUID
	amount, interchange int64
	final               bool
	businessDate        time.Time
}

// captureResult is what both a first run and a replay hand back.
type captureResult struct {
	tx        *ledgerv1.Transaction
	hold      *db.Hold
	matchKind string
	overdrawn bool
}

func validateCapture(req *ledgerv1.CaptureHoldRequest) (captureRequest, error) {
	c := captureRequest{
		key: req.GetIdempotencyKey(), lifecycleID: req.GetLifecycleId(), interchange: req.GetInterchangeMinor(), final: req.GetFinal(),
	}
	if err := validateKeys(c.key, c.lifecycleID); err != nil {
		return c, err
	}
	var err error
	if c.amount, err = holdAmount(req.GetAmount()); err != nil {
		return c, err
	}
	if c.interchange < 0 || c.interchange > c.amount {
		return c, invalid("interchange_minor must be between 0 and the amount")
	}
	if c.accountID, err = uuid.Parse(req.GetAccountId()); err != nil {
		return c, invalid("account_id is not a UUID")
	}
	if c.businessDate, err = time.Parse(time.DateOnly, req.GetBusinessDate()); err != nil {
		return c, invalid("business_date is not YYYY-MM-DD")
	}
	return c, nil
}

// CaptureHold builds and posts the purchase clearing transaction (D customer amount; C network_payable
// amount less interchange; C interchange_revenue interchange) and settles the hold, in one database transaction.
// The match table:
//
//	hold active, final        post; hold captured; the rest of the held amount is released     matched
//	hold active, not final    post; captured_minor grows; min(amount, held) is released        matched
//	hold expired or reversed  post; hold untouched (a tombstone too)                           late
//	hold already captured     post; hold untouched                                             late
//	no hold                   post to the request's account; no hold row is created            force_post
//
// The customer debit is not funds-checked: a clearing records money already owed, so the response says
// overdrawn when the customer's available funds end below zero. The posting goes to the request's account, never to
// hold.account_id, which on a tombstone is the borrowed suspense account. When a real hold exists the two must agree.
//
// A repeated key returns the stored transaction with the stored match_kind and overdrawn and the hold as it is now.
// A key already used by another kind of call (a PostTransaction, or another hold event) is refused.
func (l *Ledger) CaptureHold(ctx context.Context, req *ledgerv1.CaptureHoldRequest) (*ledgerv1.CaptureHoldResponse, error) {
	c, err := validateCapture(req)
	if err != nil {
		return nil, err
	}
	var res captureResult
	err = l.inTx(ctx, "capture hold", func(q *db.Queries, ev *events) error {
		var err error
		res, err = captureHold(ctx, q, ev, c)
		return err
	})
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.CaptureHoldResponse{Transaction: res.tx, MatchKind: matchKinds[res.matchKind], Overdrawn: res.overdrawn}
	if res.hold != nil {
		resp.Hold = holdProto(*res.hold)
	}
	return resp, nil
}

func captureHold(ctx context.Context, q *db.Queries, ev *events, c captureRequest) (captureResult, error) {
	account, err := q.GetAccountByID(ctx, c.accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return captureResult{}, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	if err != nil {
		return captureResult{}, err
	}
	var hold *db.Hold
	switch h, err := q.LockHoldByLifecycle(ctx, c.lifecycleID); {
	case err == nil && h.Status == holdPending: // no hold has landed yet; the lock still orders this capture with the base hold
	case err == nil:
		hold = &h
	case !errors.Is(err, pgx.ErrNoRows):
		return captureResult{}, err
	}

	// A repeat is answered before anything else is decided: the hold may have moved on since the first run.
	stored, err := storedTransaction(ctx, q, c.key)
	if err == nil {
		return replayCapture(stored, hold, c)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return captureResult{}, err
	}

	if hold != nil && hold.AccountID != tombstoneAccountID && hold.AccountID != c.accountID {
		return captureResult{}, errAccountMismatch
	}
	kind, release := matchKindAndRelease(hold, c)
	entries := clearingEntries(account.Code, c)
	if err := posting.Validate(posting.Clearing, entries, nil); err != nil {
		return captureResult{}, postingRefusal(err)
	}
	accounts, err := loadAccounts(ctx, q, entries)
	if err != nil {
		return captureResult{}, err
	}
	overdrawn, err := lockAndCheckOverdrawn(ctx, q, accounts, account.ID, c.amount, release)
	if err != nil {
		return captureResult{}, err
	}
	ref, err := structpb.NewStruct(map[string]any{refLifecycleID: c.lifecycleID, refMatchKind: kind, refOverdrawn: overdrawn})
	if err != nil {
		return captureResult{}, err
	}
	tx, created, err := insertPosting(ctx, q, ev, postRequest{
		key: c.key, typ: posting.Clearing, businessDate: c.businessDate, entries: entries, reference: ref,
	})
	if err != nil {
		return captureResult{}, err
	}
	if !created {
		// Another request committed this key while this one waited for the balance locks (no hold row to queue on).
		return replayCapture(tx, hold, c)
	}
	if hold != nil && hold.Status == holdActive {
		if hold, err = settleActiveHold(ctx, q, ev, *hold, c, release); err != nil {
			return captureResult{}, err
		}
	}
	if overdrawn {
		if err := reportOverdrawn(ctx, q, ev, tx, account.Code); err != nil {
			return captureResult{}, err
		}
	}
	return captureResult{tx: tx, hold: hold, matchKind: kind, overdrawn: overdrawn}, nil
}

// matchKindAndRelease applies the match table: which kind this clearing is, and how much of the hold it releases.
func matchKindAndRelease(hold *db.Hold, c captureRequest) (kind string, release int64) {
	switch {
	case hold == nil:
		return "force_post", 0
	case hold.Status != holdActive:
		return "late", 0
	case c.final:
		return "matched", hold.HeldMinor
	default:
		return "matched", min(c.amount, hold.HeldMinor)
	}
}

func clearingEntries(customerCode string, c captureRequest) []posting.Entry {
	entry := func(code string, d posting.Direction, minor int64) posting.Entry {
		return posting.Entry{AccountCode: code, Direction: d, Amount: money.Amount{Minor: minor, Currency: posting.Currency}}
	}
	entries := []posting.Entry{entry(customerCode, posting.Debit, c.amount)}
	if c.amount > c.interchange {
		entries = append(entries, entry("network_payable", posting.Credit, c.amount-c.interchange))
	}
	if c.interchange > 0 {
		entries = append(entries, entry("interchange_revenue", posting.Credit, c.interchange))
	}
	return entries
}

// lockAndCheckOverdrawn locks every balance row the clearing will touch, in ascending ID (the order applyBalances
// updates them in, so the global lock order holds), and reports whether the customer's available funds will be
// below zero afterwards. The flag has to be known before the transaction row is inserted, and that row can
// never be updated, so the customer row cannot simply be read after the posting.
func lockAndCheckOverdrawn(ctx context.Context, q *db.Queries, accounts map[string]db.GetAccountsByCodesRow, customerID uuid.UUID, amount, release int64) (bool, error) {
	ids := make([]uuid.UUID, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	rows, err := q.LockBalances(ctx, ids)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.AccountID == customerID {
			// posted - amount - (held - release) < 0, in big integers: a customer near the int64 limits must not wrap.
			posted := new(big.Int).Add(big.NewInt(r.PostedMinor), big.NewInt(release))
			owed := new(big.Int).Add(big.NewInt(amount), big.NewInt(r.HeldMinor))
			return posted.Cmp(owed) < 0, nil
		}
	}
	return false, errors.New("customer balance row missing")
}

// settleActiveHold moves an active hold on a capture: the capture event, the hold's own columns and the
// customer's held balance, in the hold-then-balance order.
func settleActiveHold(ctx context.Context, q *db.Queries, ev *events, hold db.Hold, c captureRequest, release int64) (*db.Hold, error) {
	claimed, err := claim(ctx, q, hold.ID, c.key, eventCapture, c.amount)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, errKeyReused // the key names another hold event (a place, an increment...), not this capture
	}
	updated, err := q.CaptureActiveHold(ctx, db.CaptureActiveHoldParams{ID: hold.ID, AmountMinor: c.amount, ReleaseMinor: release, Final: c.final})
	if err != nil {
		return nil, err
	}
	return &updated, releaseFunds(ctx, q, ev, updated, release, eventsv1.HoldReleased_REASON_CAPTURED, "")
}

// replayCapture answers a repeated key from the stored transaction. The stored row must be this capture's own:
// a clearing the ledger built for the same lifecycle. Anything else under the key is another call's.
func replayCapture(stored *ledgerv1.Transaction, hold *db.Hold, c captureRequest) (captureResult, error) {
	fields := stored.GetReference().GetFields()
	kind := fields[refMatchKind].GetStringValue()
	if _, known := matchKinds[kind]; !known || stored.Type != string(posting.Clearing) || fields[refLifecycleID].GetStringValue() != c.lifecycleID {
		return captureResult{}, errKeyReused
	}
	return captureResult{tx: stored, hold: hold, matchKind: kind, overdrawn: fields[refOverdrawn].GetBoolValue()}, nil
}
