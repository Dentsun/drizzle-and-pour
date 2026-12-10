package service

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// Hold statuses and hold_events kinds, as the migration's CHECK constraints spell them.
const (
	holdPending  = "pending"
	holdActive   = "active"
	holdCaptured = "captured"
	holdReversed = "reversed"
	holdExpired  = "expired"

	eventPlace     = "place"
	eventIncrement = "increment"
	eventReverse   = "reverse"
	eventCapture   = "capture"
	eventExpire    = "expire"
	eventTombstone = "tombstone"
)

// tombstoneAccountID is the seeded suspense account. A release that overtakes its authorization has no account
// to name (ReleaseHoldRequest carries none) but holds.account_id is NOT NULL, so the tombstone borrows this one.
// The row is never active, so it counts in no balance.
var tombstoneAccountID = uuid.MustParse("00000000-0000-7000-8000-000000000006")

var (
	errKeyReused = refusal(codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING,
		"the idempotency key is already used by another hold")
	errHoldExists = refusal(codes.AlreadyExists, commonv1.Reason_REASON_INVALID_POSTING,
		"a hold already exists for this lifecycle under another idempotency key")
	errNotIncrement = refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING,
		"increment_key names an event that is not an increment")
	errInsufficient = refusal(codes.FailedPrecondition, commonv1.Reason_REASON_INSUFFICIENT_FUNDS,
		"available funds are below the amount")
	errNotActive = refusal(codes.FailedPrecondition, commonv1.Reason_REASON_HOLD_NOT_ACTIVE, "the hold is not active")
	errReversed  = refusal(codes.FailedPrecondition, commonv1.Reason_REASON_LIFECYCLE_REVERSED,
		"a reversal for this lifecycle or increment already exists")
	errNoHold = refusal(codes.NotFound, commonv1.Reason_REASON_HOLD_NOT_FOUND, "no hold for this lifecycle")
)

func invalid(msg string) error {
	return refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING, msg)
}

func holdProto(h db.Hold) *ledgerv1.Hold {
	status := ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED
	switch h.Status {
	case holdActive:
		status = ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
	case holdCaptured:
		status = ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED
	case holdReversed:
		status = ledgerv1.HoldStatus_HOLD_STATUS_REVERSED
	case holdExpired:
		status = ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED
	}
	return &ledgerv1.Hold{
		Id: h.ID.String(), AccountId: h.AccountID.String(), LifecycleId: h.LifecycleID,
		AuthorizedMinor: h.AuthorizedMinor, CapturedMinor: h.CapturedMinor, HeldMinor: h.HeldMinor, Status: status,
		ExpiresAt: timestamppb.New(h.ExpiresAt), CreatedAt: timestamppb.New(h.CreatedAt), UpdatedAt: timestamppb.New(h.UpdatedAt),
	}
}

// holdAmount validates a Money field: positive, in the one supported currency.
func holdAmount(m *commonv1.Money) (int64, error) {
	switch {
	case m.GetAmountMinor() <= 0:
		return 0, invalid("amount must be positive")
	case m.GetCurrency() != posting.Currency:
		return 0, refusal(codes.InvalidArgument, commonv1.Reason_REASON_CURRENCY_NOT_SUPPORTED, "the ledger holds only USD")
	}
	return m.GetAmountMinor(), nil
}

// claim inserts the call's hold_events row, which is the idempotency claim. False means the key was claimed
// before: by an earlier run of this call, or by another hold's call.
func claim(ctx context.Context, q *db.Queries, holdID uuid.UUID, key, kind string, amount int64) (bool, error) {
	_, err := q.InsertHoldEvent(ctx, db.InsertHoldEventParams{HoldID: holdID, IdempotencyKey: key, Kind: kind, AmountMinor: amount})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// storedEvent reads the event already stored under key, which must belong to h and, when kinds is given, be of
// one of those kinds: a key reused on another hold or for another operation is refused, not answered with h.
func storedEvent(ctx context.Context, q *db.Queries, h db.Hold, key string, kinds ...string) (db.GetHoldEventByKeyRow, error) {
	ev, err := q.GetHoldEventByKey(ctx, key)
	if err == nil && (ev.HoldID != h.ID || len(kinds) > 0 && !slices.Contains(kinds, ev.Kind)) {
		return ev, errKeyReused
	}
	return ev, err
}

// PlaceHold reserves amount on a customer account for one lifecycle. The funds check and the reservation are one
// conditional UPDATE (INV-4), the last statement before the commit; if it matches no row the whole call, including the
// new hold row and its event, rolls back. A repeated key returns the stored hold in its current state. A lifecycle
// that was reversed first (a tombstone, or a fully released hold) fails with LIFECYCLE_REVERSED unless the key is the
// original one.
func (l *Ledger) PlaceHold(ctx context.Context, req *ledgerv1.PlaceHoldRequest) (*ledgerv1.PlaceHoldResponse, error) {
	accountID, amount, err := validatePlace(req)
	if err != nil {
		return nil, err
	}
	var hold db.Hold
	err = l.inTx(ctx, "place hold", func(q *db.Queries, ev *events) error {
		var err error
		hold, err = placeHold(ctx, q, ev, req, accountID, amount)
		return err
	})
	if err != nil {
		return nil, err
	}
	if l.AfterPlaceHold != nil {
		l.AfterPlaceHold(req.GetLifecycleId())
	}
	return &ledgerv1.PlaceHoldResponse{Hold: holdProto(hold)}, nil
}

func validatePlace(req *ledgerv1.PlaceHoldRequest) (accountID uuid.UUID, amount int64, err error) {
	if err := validateKeys(req.GetIdempotencyKey(), req.GetLifecycleId()); err != nil {
		return uuid.Nil, 0, err
	}
	if amount, err = holdAmount(req.GetAmount()); err != nil {
		return uuid.Nil, 0, err
	}
	if accountID, err = uuid.Parse(req.GetAccountId()); err != nil {
		return uuid.Nil, 0, invalid("account_id is not a UUID")
	}
	if req.GetExpiresAt().CheckValid() != nil {
		return uuid.Nil, 0, invalid("expires_at is required")
	}
	return accountID, amount, nil
}

// validateKeys checks the two texts every hold call carries.
func validateKeys(key, lifecycleID string) error {
	if key == "" || lifecycleID == "" {
		return invalid("idempotency_key and lifecycle_id are required")
	}
	if err := checkText("idempotency_key", key); err != nil {
		return err
	}
	return checkText("lifecycle_id", lifecycleID)
}

func placeHold(ctx context.Context, q *db.Queries, ev *events, req *ledgerv1.PlaceHoldRequest, accountID uuid.UUID, amount int64) (db.Hold, error) {
	account, err := q.GetAccountByID(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Hold{}, refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "no such account")
	}
	if err != nil {
		return db.Hold{}, err
	}
	if !posting.IsCustomerCode(account.Code) {
		return db.Hold{}, invalid("holds are allowed on customer accounts only")
	}
	hold, err := q.InsertHold(ctx, db.InsertHoldParams{
		AccountID: accountID, LifecycleID: req.GetLifecycleId(), AmountMinor: amount, ExpiresAt: req.GetExpiresAt().AsTime(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// An increment void that overtook this authorization left a pending row: the hold takes it over, keeping its tombstone.
		hold, err = q.ActivatePendingHold(ctx, db.ActivatePendingHoldParams{
			AccountID: accountID, LifecycleID: req.GetLifecycleId(), AmountMinor: amount, ExpiresAt: req.GetExpiresAt().AsTime(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return existingForPlace(ctx, q, req.GetLifecycleId(), req.GetIdempotencyKey())
		}
	}
	if err != nil {
		return db.Hold{}, err
	}
	if claimed, err := claim(ctx, q, hold.ID, req.GetIdempotencyKey(), eventPlace, amount); err != nil || !claimed {
		if err == nil {
			err = errKeyReused
		}
		return db.Hold{}, err
	}
	// The event rolls back with the call if the funds check fails. Writing it first leaves the balance row, where
	// same-account holds queue, to the last statement before the commit.
	if err := ev.holdPlaced(hold); err != nil {
		return db.Hold{}, err
	}
	if err := ev.write(ctx); err != nil {
		return db.Hold{}, err
	}
	// Lock order: the new hold row, then the balance row.
	n, err := q.ReserveFunds(ctx, db.ReserveFundsParams{AccountID: accountID, AmountMinor: amount})
	if err != nil {
		return db.Hold{}, err
	}
	if n == 0 {
		return db.Hold{}, errInsufficient
	}
	return hold, nil
}

// existingForPlace answers a PlaceHold whose lifecycle already has a hold row.
func existingForPlace(ctx context.Context, q *db.Queries, lifecycleID, key string) (db.Hold, error) {
	hold, err := q.GetHoldByLifecycle(ctx, lifecycleID)
	if err != nil {
		return hold, err
	}
	ev, err := q.GetHoldEventByKey(ctx, key)
	switch {
	case err == nil && ev.HoldID == hold.ID && ev.Kind == eventPlace:
		return hold, nil
	case err == nil:
		return hold, errKeyReused
	case !errors.Is(err, pgx.ErrNoRows):
		return hold, err
	case hold.Status == holdReversed:
		return hold, errReversed
	}
	return hold, errHoldExists
}

// IncrementHold adds amount to an active hold, keyed inc:<lifecycle_id>:<DE11>. The hold row is locked first,
// so a concurrent void of this increment, a duplicate and a release all queue behind each other. A tombstone
// under the key (the increment's void arrived first) fails with LIFECYCLE_REVERSED.
func (l *Ledger) IncrementHold(ctx context.Context, req *ledgerv1.IncrementHoldRequest) (*ledgerv1.IncrementHoldResponse, error) {
	amount, err := validateIncrement(req)
	if err != nil {
		return nil, err
	}
	var hold db.Hold
	err = l.inTx(ctx, "increment hold", func(q *db.Queries, ev *events) error {
		var err error
		hold, err = incrementHold(ctx, q, ev, req, amount)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ledgerv1.IncrementHoldResponse{Hold: holdProto(hold)}, nil
}

func validateIncrement(req *ledgerv1.IncrementHoldRequest) (int64, error) {
	if err := validateKeys(req.GetIdempotencyKey(), req.GetLifecycleId()); err != nil {
		return 0, err
	}
	return holdAmount(req.GetAmount())
}

func incrementHold(ctx context.Context, q *db.Queries, ev *events, req *ledgerv1.IncrementHoldRequest, amount int64) (db.Hold, error) {
	hold, err := q.LockHoldByLifecycle(ctx, req.GetLifecycleId())
	if errors.Is(err, pgx.ErrNoRows) || err == nil && hold.Status == holdPending {
		return hold, errNoHold
	}
	if err != nil {
		return hold, err
	}
	claimed, err := claim(ctx, q, hold.ID, req.GetIdempotencyKey(), eventIncrement, amount)
	if err != nil {
		return hold, err
	}
	if !claimed {
		ev, err := storedEvent(ctx, q, hold, req.GetIdempotencyKey(), eventIncrement, eventTombstone)
		if err != nil {
			return hold, err
		}
		if ev.Kind == eventTombstone {
			return hold, errReversed
		}
		return hold, nil
	}
	if hold.Status != holdActive {
		return hold, errNotActive
	}
	n, err := q.ReserveFunds(ctx, db.ReserveFundsParams{AccountID: hold.AccountID, AmountMinor: amount})
	if err != nil {
		return hold, err
	}
	if n == 0 {
		return hold, errInsufficient
	}
	hold, err = q.IncreaseHold(ctx, db.IncreaseHoldParams{ID: hold.ID, AmountMinor: amount})
	if err != nil {
		return hold, err
	}
	return hold, ev.holdChanged(hold, amount, req.GetIdempotencyKey())
}

// ReleaseHold gives funds back in one of four ways, chosen by what exists:
//   - no hold, no increment_key: a tombstone hold (status reversed) that makes a later PlaceHold fail;
//   - no hold, increment_key set: a pending row that holds nothing and carries the increment's tombstone, so the late
//     base PlaceHold still lands (it takes the row over) and the late IncrementHold fails; the reply names no hold;
//   - increment_key empty: a full release (amount 0, or at least the remaining held: status reversed; a pending row
//     becomes a tombstone) or a partial one (the hold stays active);
//   - increment_key set: only that increment's stored amount comes back; if the increment never landed, a
//     tombstone event under its key makes a late IncrementHold fail. An increment is voided once per hold
//     (ADR 0037): a later void under another release key returns the hold as it is, even when it has ended.
//
// A partial release or a void lowers authorized_minor and held_minor together; a full release leaves authorized_minor
// as it was and sets held_minor to 0.
func (l *Ledger) ReleaseHold(ctx context.Context, req *ledgerv1.ReleaseHoldRequest) (*ledgerv1.ReleaseHoldResponse, error) {
	if err := validateRelease(req); err != nil {
		return nil, err
	}
	var hold *db.Hold
	err := l.inTx(ctx, "release hold", func(q *db.Queries, ev *events) error {
		var err error
		hold, err = releaseHold(ctx, q, ev, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ReleaseHoldResponse{}
	if hold != nil && hold.Status != holdPending {
		resp.Hold = holdProto(*hold)
	}
	return resp, nil
}

func validateRelease(req *ledgerv1.ReleaseHoldRequest) error {
	if err := validateKeys(req.GetIdempotencyKey(), req.GetLifecycleId()); err != nil {
		return err
	}
	if req.GetAmountMinor() < 0 {
		return invalid("amount_minor must not be negative")
	}
	return checkText("increment_key", req.GetIncrementKey())
}

func releaseHold(ctx context.Context, q *db.Queries, ev *events, req *ledgerv1.ReleaseHoldRequest) (*db.Hold, error) {
	hold, err := q.LockHoldByLifecycle(ctx, req.GetLifecycleId())
	if errors.Is(err, pgx.ErrNoRows) {
		status := holdReversed
		if req.GetIncrementKey() != "" {
			status = holdPending // voidIncrement below writes the increment's tombstone on it
		}
		hold, err = q.InsertTombstoneHold(ctx, db.InsertTombstoneHoldParams{AccountID: tombstoneAccountID, LifecycleID: req.GetLifecycleId(), Status: status})
		switch {
		case err == nil && status == holdReversed:
			claimed, err := claim(ctx, q, hold.ID, req.GetIdempotencyKey(), eventReverse, 0)
			if err == nil && !claimed {
				err = errKeyReused
			}
			return &hold, err
		case errors.Is(err, pgx.ErrNoRows):
			// Another call created the hold while this one waited on the unique index; it has committed, so lock it.
			hold, err = q.LockHoldByLifecycle(ctx, req.GetLifecycleId())
		}
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if req.GetIncrementKey() != "" {
		return voidIncrement(ctx, q, ev, hold, req)
	}
	amount := req.GetAmountMinor()
	if amount == 0 || amount >= hold.HeldMinor {
		amount = hold.HeldMinor
	}
	claimed, err := claim(ctx, q, hold.ID, req.GetIdempotencyKey(), eventReverse, amount)
	if err != nil {
		return nil, err
	}
	if !claimed {
		if _, err := storedEvent(ctx, q, hold, req.GetIdempotencyKey(), eventReverse); err != nil {
			return nil, err
		}
		return &hold, nil
	}
	if hold.Status != holdActive && hold.Status != holdPending {
		return nil, errNotActive
	}
	if amount == hold.HeldMinor { // a pending row holds 0, so it always ends here, as a tombstone
		hold, err = q.ReverseHold(ctx, hold.ID)
	} else {
		hold, err = q.DecreaseHold(ctx, db.DecreaseHoldParams{ID: hold.ID, AmountMinor: amount})
	}
	if err != nil {
		return nil, err
	}
	return &hold, releaseFunds(ctx, q, ev, hold, amount, eventsv1.HoldReleased_REASON_REVERSED, "")
}

func voidIncrement(ctx context.Context, q *db.Queries, ev *events, hold db.Hold, req *ledgerv1.ReleaseHoldRequest) (*db.Hold, error) {
	inc, err := storedEvent(ctx, q, hold, req.GetIncrementKey())
	unseen := errors.Is(err, pgx.ErrNoRows)
	switch {
	case err != nil && !unseen:
		return nil, err
	case !unseen && inc.Kind != eventIncrement && inc.Kind != eventTombstone:
		return nil, errNotIncrement
	}
	voided, err := q.IncrementVoided(ctx, db.IncrementVoidedParams{HoldID: hold.ID, VoidsKey: req.GetIncrementKey()})
	if err != nil {
		return nil, err
	}
	amount := int64(0)
	if !voided && !unseen && inc.Kind == eventIncrement {
		amount = min(inc.AmountMinor, hold.HeldMinor)
	}
	// The void's own key is claimed in every branch, so reusing it later for another release replays this void.
	// Only the first void of an increment carries the marker; the hold row lock orders concurrent voids.
	voidsKey := pgtype.Text{String: req.GetIncrementKey(), Valid: !voided}
	_, err = q.InsertIncrementVoid(ctx, db.InsertIncrementVoidParams{
		HoldID: hold.ID, IdempotencyKey: req.GetIdempotencyKey(), AmountMinor: amount, VoidsKey: voidsKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := storedEvent(ctx, q, hold, req.GetIdempotencyKey(), eventReverse); err != nil {
			return nil, err
		}
		return &hold, nil
	}
	if err != nil {
		return nil, err
	}
	if voided {
		return &hold, nil
	}
	if unseen {
		claimed, err := claim(ctx, q, hold.ID, req.GetIncrementKey(), eventTombstone, 0)
		if err == nil && !claimed {
			err = errKeyReused
		}
		return &hold, err
	}
	if inc.Kind == eventTombstone {
		return &hold, nil
	}
	if hold.Status != holdActive {
		return nil, errNotActive
	}
	hold, err = q.DecreaseHold(ctx, db.DecreaseHoldParams{ID: hold.ID, AmountMinor: amount})
	if err != nil {
		return nil, err
	}
	return &hold, releaseFunds(ctx, q, ev, hold, amount, eventsv1.HoldReleased_REASON_REVERSED, req.GetIncrementKey())
}

// releaseFunds gives amount of h's held money back to the account's available funds and records hold.released.
// h is the hold after the change; incrementKey names the increment a void releases, else it is empty. Releasing nothing does neither.
func releaseFunds(ctx context.Context, q *db.Queries, ev *events, h db.Hold, amount int64, reason eventsv1.HoldReleased_Reason, incrementKey string) error {
	if amount == 0 {
		return nil
	}
	if err := q.ReleaseFunds(ctx, db.ReleaseFundsParams{AccountID: h.AccountID, AmountMinor: amount}); err != nil {
		return err
	}
	return ev.holdReleased(h, amount, reason, incrementKey)
}
