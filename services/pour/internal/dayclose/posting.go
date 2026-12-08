package dayclose

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

// matchKinds maps the ledger's match kind to the stored one.
var matchKinds = map[ledgerv1.MatchKind]string{
	ledgerv1.MatchKind_MATCH_KIND_MATCHED:    "matched",
	ledgerv1.MatchKind_MATCH_KIND_LATE:       "late",
	ledgerv1.MatchKind_MATCH_KIND_FORCE_POST: "force_post",
}

// PostRecords posts the accepted file's pending records to the ledger in seq order, each under the key
// clr:<file_id>:<seq>: a purchase through CaptureHold, a refund through PostTransaction. Each record then commits on
// its own with its clearing.record.posted and any clearing.exception. A card policy does not know is not posted: the
// record becomes unknown_card, raises an exception and blocks the batch, and the run goes on. A retry, or an attempt
// overlapping another, skips what is already settled, and the ledger key makes a repeated call one transaction.
func (a *Activities) PostRecords(ctx context.Context, ref FileRef) error {
	date, err := time.Parse(dateLayout, ref.BusinessDate)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	fileID, err := uuid.Parse(ref.FileID)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("file ID must be a UUID", "bad_file_id", nil)
	}
	// Read in full before the loop: a cursor held across a record's transaction would need a second connection.
	records, err := db.New(a.Pool).ListPendingRecords(ctx, fileID)
	if err != nil {
		return fmt.Errorf("list pending records of clearing file %s: %w", ref.FileID, err)
	}
	runID := activity.GetInfo(ctx).WorkflowExecution.RunID
	crashAt := crashRecord(a.CrashAfter, len(records))
	for i, r := range records {
		var crash func(key string)
		if i+1 == crashAt {
			crash = a.Crash
		}
		if err := a.postRecord(ctx, ref, date, runID, r, crash); err != nil {
			// shortcut: a ledger refusal retries until an operator terminates the run; give it a blocked state if that happens outside tests
			return fmt.Errorf("clearing record %s:%d: %w", ref.FileID, r.Seq, err)
		}
	}
	return nil
}

// crashRecord is the pending record, counted from 1, that the crash point waits for: after, or half of pending when
// after is 0.
func crashRecord(after, pending int) int {
	if after > 0 {
		return after
	}
	return max(1, pending/2)
}

// postRecord never puts the card hash in an error: the caller names the record by file and seq. A non-nil crash runs
// once the ledger has the record and before pour marks it, so a restart finds it pending and posts it again by its key.
func (a *Activities) postRecord(ctx context.Context, ref FileRef, date time.Time, runID string, r db.ClearingRecord, crash func(key string)) error {
	now := a.Clock.Now()
	exception := func(typ string) (outbox.Event, error) {
		return outbox.Enveloped("clearing", ref.BusinessDate, "clearing.exception", now, otel.Traceparent(ctx), &eventsv1.ClearingException{
			BusinessDate: ref.BusinessDate, Type: typ, FileId: ref.FileID, Seq: r.Seq, LifecycleId: r.LifecycleID,
		})
	}

	card, err := a.Policy.ResolveCard(ctx, &policyv1.ResolveCardRequest{PanHmac: r.PanHmac})
	if cardNotFound(err) {
		ev, err := exception("unknown_card")
		if err != nil {
			return err
		}
		return a.settle(ctx, func(q *db.Queries) (int64, []outbox.Event, error) {
			n, err := q.MarkRecordUnknownCard(ctx, db.MarkRecordUnknownCardParams{ID: r.ID, Now: now})
			if err != nil || n == 0 {
				return n, nil, err
			}
			reason := reasonUnknownCard
			blocked, err := q.BlockBatch(ctx, db.BlockBatchParams{BusinessDate: date, BlockReason: &reason, RunID: runID, Now: now})
			if err != nil || blocked == 0 {
				return n, nil, err
			}
			ev, err := blockedEvent(ctx, ref.BusinessDate, reason, now)
			return n, []outbox.Event{ev}, err
		}, ev)
	}
	if err != nil {
		return fmt.Errorf("resolve card: %w", err)
	}

	key := clearingKey(ref.FileID, r.Seq)
	var txID, match, exType string
	if r.Kind == "refund" {
		if txID, err = a.postRefund(ctx, ref, key, card.GetLedgerAccountId(), r); err != nil {
			return err
		}
	} else {
		resp, err := a.Ledger.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
			IdempotencyKey: key, LifecycleId: r.LifecycleID, AccountId: card.GetLedgerAccountId(),
			Amount: &commonv1.Money{AmountMinor: r.AmountMinor, Currency: r.Currency}, InterchangeMinor: r.InterchangeMinor,
			Final: r.Final, BusinessDate: ref.BusinessDate,
		})
		if err != nil {
			return fmt.Errorf("capture hold: %w", err)
		}
		var ok bool
		if match, ok = matchKinds[resp.GetMatchKind()]; !ok {
			return fmt.Errorf("capture hold: ledger answered match kind %s", resp.GetMatchKind())
		}
		txID, exType = resp.GetTransaction().GetId(), exceptionType(resp.GetMatchKind(), resp.GetHold())
	}
	if crash != nil {
		crash(key)
	}

	posted, err := outbox.Enveloped("clearing", ref.BusinessDate, "clearing.record.posted", now, otel.Traceparent(ctx), &eventsv1.ClearingRecordPosted{
		BusinessDate: ref.BusinessDate, FileId: ref.FileID, Seq: r.Seq, LifecycleId: r.LifecycleID, Kind: r.Kind,
		AmountMinor: r.AmountMinor, InterchangeMinor: r.InterchangeMinor, Currency: r.Currency, MatchKind: match,
		LedgerTransactionId: txID,
	})
	if err != nil {
		return err
	}
	events := []outbox.Event{posted}
	if exType != "" {
		ev, err := exception(exType)
		if err != nil {
			return err
		}
		events = append(events, ev)
	}
	var stored *string
	if match != "" {
		stored = &match
	}
	return a.settle(ctx, func(q *db.Queries) (int64, []outbox.Event, error) {
		n, err := q.MarkRecordPosted(ctx, db.MarkRecordPostedParams{ID: r.ID, MatchKind: stored, LedgerTxID: &txID, Now: now})
		return n, nil, err
	}, events...)
}

// postRefund credits the card's ledger account, found by its ID, and returns the ledger transaction ID.
func (a *Activities) postRefund(ctx context.Context, ref FileRef, key, ledgerAccountID string, r db.ClearingRecord) (string, error) {
	bal, err := a.Ledger.GetBalance(ctx, &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountId{AccountId: ledgerAccountID}})
	if err != nil {
		return "", fmt.Errorf("find the refund's account: %w", err)
	}
	reference, err := structpb.NewStruct(map[string]any{"lifecycle_id": r.LifecycleID, "clearing_record_id": r.ID.String()})
	if err != nil {
		return "", err
	}
	resp, err := a.Ledger.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key, Type: "refund", BusinessDate: ref.BusinessDate,
		Entries: refundEntries(bal.GetBalance().GetAccountCode(), r.AmountMinor, r.InterchangeMinor), Reference: reference,
	})
	if err != nil {
		return "", fmt.Errorf("post refund: %w", err)
	}
	return resp.GetTransaction().GetId(), nil
}

// settle stores one record's outcome in one transaction. mark changes the record only while it is still pending; only
// then are the events inserted, with any mark returns. No row changed means another attempt settled the record first,
// so nothing is published.
func (a *Activities) settle(ctx context.Context, mark func(*db.Queries) (int64, []outbox.Event, error), events ...outbox.Event) error {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	n, extra, err := mark(db.New(tx))
	if err != nil || n == 0 {
		return err
	}
	for _, ev := range append(events, extra...) {
		if err := outbox.Insert(ctx, tx, ev); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// clearingKey is the ledger idempotency key of one clearing record, so every attempt at the record posts it once.
func clearingKey(fileID string, seq int32) string { return fmt.Sprintf("clr:%s:%d", fileID, seq) }

// exceptionType is the clearing.exception a posted purchase raises, or "" for none. It never compares captured with
// authorized: a tip captures more than was authorized and is normal. A LATE replay returns the hold as it is now, and
// captured, expired and reversed are final, so the answer is the same on every attempt.
func exceptionType(kind ledgerv1.MatchKind, hold *ledgerv1.Hold) string {
	switch {
	case kind == ledgerv1.MatchKind_MATCH_KIND_FORCE_POST:
		return "force_post"
	case kind != ledgerv1.MatchKind_MATCH_KIND_LATE:
		return ""
	case hold.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED:
		return "over_capture"
	default:
		return "late_clearing"
	}
}

// cardNotFound reports policy's refusal of an unknown card, by its reason, never its message.
func cardNotFound(err error) bool {
	s, ok := status.FromError(err)
	if !ok || err == nil {
		return false
	}
	for _, d := range s.Details() {
		if pe, ok := d.(*policyv1.PolicyError); ok && pe.GetReason() == commonv1.Reason_REASON_CARD_NOT_FOUND {
			return true
		}
	}
	return false
}

// refundEntries credits the customer the whole refund: network_payable gives the amount less the take-back and
// interchange_revenue gives the take-back (ADR 0099). The ledger refuses a zero amount, so a zero leg is left out.
func refundEntries(customerCode string, amountMinor, takeBackMinor int64) []*ledgerv1.Entry {
	var entries []*ledgerv1.Entry
	if amountMinor > takeBackMinor {
		entries = append(entries, &ledgerv1.Entry{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: amountMinor - takeBackMinor})
	}
	if takeBackMinor > 0 {
		entries = append(entries, &ledgerv1.Entry{AccountCode: "interchange_revenue", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: takeBackMinor})
	}
	return append(entries, &ledgerv1.Entry{AccountCode: customerCode, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: amountMinor})
}
