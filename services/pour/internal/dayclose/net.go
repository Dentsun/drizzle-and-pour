package dayclose

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

// ExpireHolds asks the ledger to expire every hold that ended by the close of the business date: as_of is the last
// microsecond of that date (clock.EndOfDate), the instant card-auth counts a hold's life from, so a hold placed on D
// with a 7-day life survives the closes of D to D+6 and expires at the close of D+7. The ledger keys each expiry
// expire:<as_of date>:<hold id>, so a retry expires nothing twice; the list it returns is not used, because a retry gets
// an incomplete one.
func (a *Activities) ExpireHolds(ctx context.Context, businessDate string) error {
	date, err := time.Parse(dateLayout, businessDate)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	if _, err := a.Ledger.ExpireHolds(ctx, &ledgerv1.ExpireHoldsRequest{AsOf: timestamppb.New(clock.EndOfDate(date))}); err != nil {
		return fmt.Errorf("expire holds for %s: %w", businessDate, err)
	}
	return nil
}

// ComputeNet sums what the accepted file's records posted, net = purchases - refunds - interchange, and in one
// transaction marks the batch computed with the totals, the file processed, and publishes clearing.file.processed.
// A day with an unknown_card record is derived blocked again here from the records, not from the batch row: a new run
// resets the row to running and posting skips settled records. A blocked day gets no net and no clearing event; only a
// call that moves the batch into the unknown_card block publishes settlement.blocked. A record still pending is an
// error, so the step retries and never reports a partial net. A retry after the commit changes nothing, publishes
// nothing and returns the stored net. A new run after a reset refills the batch but publishes nothing: the event goes
// out when the file first moves from validated to processed, which no run undoes.
func (a *Activities) ComputeNet(ctx context.Context, ref FileRef) (Net, error) {
	date, err := time.Parse(dateLayout, ref.BusinessDate)
	if err != nil {
		return Net{}, temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	fileID, err := uuid.Parse(ref.FileID)
	if err != nil {
		return Net{}, temporal.NewNonRetryableApplicationError("file ID must be a UUID", "bad_file_id", nil)
	}
	runID := activity.GetInfo(ctx).WorkflowExecution.RunID
	now := a.Clock.Now()

	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return Net{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	sums, err := q.SumRecords(ctx, fileID)
	if err != nil {
		return Net{}, fmt.Errorf("sum records of clearing file %s: %w", ref.FileID, err)
	}
	if sums.Pending > 0 {
		return Net{}, fmt.Errorf("clearing file %s still has %d records to post", ref.FileID, sums.Pending)
	}
	if sums.UnknownCards > 0 {
		if _, err := a.block(ctx, tx, ref.BusinessDate, reasonUnknownCard, now); err != nil {
			return Net{}, err
		}
		return Net{Blocked: true}, tx.Commit(ctx)
	}

	net := sums.PurchasesMinor - sums.RefundsMinor - sums.InterchangeMinor
	n, err := q.ComputeBatch(ctx, db.ComputeBatchParams{
		BusinessDate: date, FileID: &fileID, RecordCount: sums.RecordCount, RunID: runID, PurchasesMinor: sums.PurchasesMinor,
		RefundsMinor: sums.RefundsMinor, InterchangeMinor: sums.InterchangeMinor, NetMinor: net, Now: now,
	})
	if err != nil {
		return Net{}, err
	}
	if n == 0 { // an earlier attempt already computed the batch and published; the stored net is the answer
		b, err := q.GetBatch(ctx, date)
		if err != nil {
			return Net{}, err
		}
		return Net{NetMinor: b.NetMinor}, nil
	}
	first, err := q.MarkFileProcessed(ctx, db.MarkFileProcessedParams{ID: fileID, Now: now})
	if err != nil {
		return Net{}, err
	}
	if first == 0 { // a new run refilled the batch of a file an earlier run already processed: the event is out
		return Net{NetMinor: net}, tx.Commit(ctx)
	}
	ev, err := outbox.Enveloped("clearing", ref.BusinessDate, "clearing.file.processed", now, otel.Traceparent(ctx), &eventsv1.ClearingFileProcessed{
		BusinessDate: ref.BusinessDate, FileId: ref.FileID, RecordCount: sums.RecordCount, PurchasesMinor: sums.PurchasesMinor,
		RefundsMinor: sums.RefundsMinor, InterchangeMinor: sums.InterchangeMinor, NetMinor: net,
	})
	if err != nil {
		return Net{}, err
	}
	if err := outbox.Insert(ctx, tx, ev); err != nil {
		return Net{}, err
	}
	return Net{NetMinor: net}, tx.Commit(ctx)
}
