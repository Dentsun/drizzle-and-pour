package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	moov "github.com/moov-io/iso8583"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

// decision is what a 0100 comes to: a response code and, for an approval, its approval code and hold.
type decision struct {
	code            string
	approvalCode    string
	holdID          string
	accountID       string
	ledgerAccountID string
}

// authorize handles a 0100, an authorization or an incremental. Any failure that is not a typed refusal takes one
// path: mark the row void_pending, then answer from the row (markVoid).
func (h *Handler) authorize(ctx context.Context, msg *moov.Message) (*moov.Message, string) {
	start := h.clock.Now()
	r, err := parseAuth(msg, h.opts.PANKey, h.clock.Now())
	h.observe(ctx, "parse", start)
	if err != nil {
		slog.WarnContext(ctx, "card-auth: format error", "mti", "0100", "err", err)
		return formatError(msg)
	}
	annotate(ctx, r)

	c, err := h.claim(ctx, r)
	if err != nil {
		slog.ErrorContext(ctx, "card-auth: claim failed", "stan", r.stan, "err", err)
		return nil, outcomeNoReply
	}
	if c.refused {
		slog.WarnContext(ctx, "card-auth: lifecycle already has a base authorization, declining", "stan", r.stan, "lifecycle_id", r.lifecycle)
		return newReply(msg, codeDoNotHonor), outcomeDeclined
	}
	if !c.owner {
		return h.replay(ctx, msg, r, c.row)
	}
	ctx, cancel := h.ownerCtx(ctx, c)
	defer cancel()

	d, err := h.decideInTurn(ctx, r)
	var row db.AuthMessage
	if err == nil {
		row, err = h.complete(ctx, r, d)
	}
	if err != nil {
		slog.WarnContext(ctx, "card-auth: authorization not completed, marking it void", "stan", r.stan, "err", err)
		return h.markVoid(ctx, msg, r)
	}
	return replyFromRow(msg, row), outcomeOf(row)
}

// decideInTurn runs the rules that need no call, then decide once the card's earlier taps are done. A full line, or a
// turn that would leave less than a policy budget of the deadline, is an error, so the tap takes the void path like
// any other failure and is answered 91 without calling policy or the ledger.
func (h *Handler) decideInTurn(ctx context.Context, r *request) (decision, error) {
	switch {
	case r.procCode != "000000":
		return decision{code: codeInvalidTxn}, nil
	case r.amount == 0:
		return decision{code: codeInvalidAmount}, nil
	}

	qctx := ctx
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		qctx, cancel = context.WithDeadline(ctx, dl.Add(-h.opts.PolicyBudget))
		defer cancel()
	}
	start := h.clock.Now()
	leave, err := h.cards.enter(qctx, string(r.panHash))
	h.observe(ctx, "queue", start)
	if err != nil {
		return decision{}, fmt.Errorf("card queue: %w", err)
	}
	defer leave()
	return h.decide(ctx, r)
}

// decide calls policy, then the ledger. A returned error means the outcome is not known: the caller voids.
func (h *Handler) decide(ctx context.Context, r *request) (decision, error) {
	start := h.clock.Now()
	pctx, cancel := context.WithTimeout(ctx, h.opts.PolicyBudget)
	resp, err := h.policy.Authorize(pctx, &policyv1.AuthorizeRequest{
		PanHmac: r.panHash, Amount: &commonv1.Money{AmountMinor: r.amount, Currency: r.currency}, Mcc: r.mcc, Expiry: r.expiry,
		LifecycleId: r.lifecycle, Stan: r.stan, MerchantId: r.merchantID, MerchantName: r.merchantName,
	})
	cancel()
	h.observe(ctx, "policy", start)
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			slog.ErrorContext(ctx, "card-auth: policy refused the request as invalid", "stan", r.stan)
			return decision{code: codeSystemMalfunct}, nil
		}
		return decision{}, fmt.Errorf("policy authorize: %w", err)
	}

	d := decision{accountID: resp.GetAccountId(), ledgerAccountID: resp.GetLedgerAccountId()}
	if !resp.GetApproved() {
		if d.code = declineCode(resp.GetReason()); d.code == codeSystemMalfunct {
			slog.ErrorContext(ctx, "card-auth: policy declined with a reason that has no code", "reason", resp.GetReason().String(), "stan", r.stan)
		}
		return d, nil
	}

	// An increment grows the hold of its lifecycle, which is keyed by lifecycle alone: it must be the same card's.
	if r.kind == kindIncrement {
		own, err := h.ownsLifecycle(ctx, r, d.ledgerAccountID)
		if err != nil {
			return decision{}, fmt.Errorf("lifecycle owner: %w", err)
		}
		if !own {
			d.code = codeDoNotHonor
			return h.refused(ctx, r, d)
		}
	}

	hold, err := h.placeHold(ctx, r, d.ledgerAccountID)
	switch {
	// A hold of another account means the ledger replayed a hold that was never this card's.
	case err == nil && hold.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE && hold.GetAccountId() == d.ledgerAccountID:
		d.code, d.approvalCode, d.holdID = codeApproved, newApprovalCode(), hold.GetId()
		return d, nil
	case err == nil:
		d.code = codeDoNotHonor
	default:
		reason := ledgerReason(err)
		if reason == commonv1.Reason_REASON_UNSPECIFIED {
			return decision{}, fmt.Errorf("ledger hold: %w", err)
		}
		if d.code = ledgerRefusalCode(reason); d.code == codeSystemMalfunct {
			slog.ErrorContext(ctx, "card-auth: ledger refused the hold for a reason with no code", "reason", reason.String(), "stan", r.stan)
		}
	}
	return h.refused(ctx, r, d)
}

// refused gives back the reservation policy made, before the decline goes out; if that fails the void loop repeats it.
func (h *Handler) refused(ctx context.Context, r *request, d decision) (decision, error) {
	if err := h.releaseReservation(ctx, r); err != nil {
		return decision{}, fmt.Errorf("policy release: %w", err)
	}
	return d, nil
}

// ownsLifecycle reports whether the lifecycle's approved base authorization is on ledgerAccountID.
func (h *Handler) ownsLifecycle(ctx context.Context, r *request, ledgerAccountID string) (bool, error) {
	base, err := db.New(h.pool).ApprovedAccount(ctx, r.lifecycle)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && deref(base.LedgerAccountID) == ledgerAccountID, err
}

func (h *Handler) placeHold(ctx context.Context, r *request, ledgerAccountID string) (*ledgerv1.Hold, error) {
	start := h.clock.Now()
	defer h.observe(ctx, "ledger", start)
	lctx, cancel := context.WithTimeout(ctx, h.opts.LedgerBudget)
	defer cancel()
	amount := &commonv1.Money{AmountMinor: r.amount, Currency: r.currency}
	if r.kind == kindIncrement {
		resp, err := h.ledger.IncrementHold(lctx, &ledgerv1.IncrementHoldRequest{
			IdempotencyKey: incrementKey(r.lifecycle, r.stan), LifecycleId: r.lifecycle, Amount: amount,
		})
		return resp.GetHold(), err
	}
	resp, err := h.ledger.PlaceHold(lctx, &ledgerv1.PlaceHoldRequest{
		IdempotencyKey: "hold:" + r.lifecycle, AccountId: ledgerAccountID, LifecycleId: r.lifecycle, Amount: amount,
		ExpiresAt: timestamppb.New(h.holdExpiry(r)),
	})
	return resp.GetHold(), err
}

// holdExpiry is when the hold ends. A message that carries the network's business date counts from the end of that date,
// the instant pour closes the day at (platform/clock.EndOfDate); without one it counts from now.
func (h *Handler) holdExpiry(r *request) time.Time {
	if r.businessDate.IsZero() {
		return h.clock.Now().Add(holdLife(r.mcc))
	}
	return clock.EndOfDate(r.businessDate).Add(holdLife(r.mcc))
}

func incrementKey(lifecycle, stan string) string { return "inc:" + lifecycle + ":" + stan }

func (h *Handler) releaseReservation(ctx context.Context, r *request) error {
	return h.releaseReservationFor(ctx, r.lifecycle, r.stan, h.opts.PolicyBudget)
}

func (h *Handler) releaseReservationFor(ctx context.Context, lifecycle, stan string, budget time.Duration) error {
	start := h.clock.Now()
	defer h.observe(ctx, "policy", start)
	pctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	_, err := h.policy.Release(pctx, &policyv1.ReleaseRequest{LifecycleId: lifecycle, Stan: stan})
	return err
}

// ledgerReason is the Reason of a typed ledger refusal, or unspecified for any other failure.
func ledgerReason(err error) commonv1.Reason {
	for _, d := range status.Convert(err).Details() {
		if le, ok := d.(*ledgerv1.LedgerError); ok {
			return le.GetReason()
		}
	}
	return commonv1.Reason_REASON_UNSPECIFIED
}

// complete stores the decision and its event in one transaction. A row that is no longer in flight (a void mark, or
// another attempt's completion after a takeover, got there first) is not touched and no event is written: the reply comes from the row as it stands.
func (h *Handler) complete(ctx context.Context, r *request, d decision) (db.AuthMessage, error) {
	start := h.clock.Now()
	defer h.observe(ctx, "persist", start)
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return db.AuthMessage{}, err
	}
	defer rollback(ctx, tx)
	now := h.clock.Now()
	row, err := db.New(tx).CompleteMessage(ctx, db.CompleteMessageParams{
		DedupeKey: r.key, ResponseCode: d.code, ApprovalCode: nonEmpty(d.approvalCode), HoldID: nonEmpty(d.holdID),
		AccountID: nonEmpty(d.accountID), LedgerAccountID: nonEmpty(d.ledgerAccountID), Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		rollback(ctx, tx)
		return h.stored(ctx, r.key)
	}
	if err != nil {
		return db.AuthMessage{}, err
	}
	ev, err := authEvent(ctx, now, r, d)
	if err != nil {
		return db.AuthMessage{}, err
	}
	if err := outbox.Insert(ctx, tx, ev); err != nil {
		return db.AuthMessage{}, err
	}
	return row, tx.Commit(ctx)
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
