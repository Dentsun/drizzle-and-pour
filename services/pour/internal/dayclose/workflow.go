// Package dayclose is the DailyClose Temporal workflow and its activities. It is not named workflow so it does not
// shadow the SDK's workflow package.
package dayclose

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// TaskQueue is the queue pour's worker polls for DailyClose and its activities.
const TaskQueue = "pour-daily-close"

// WorkflowID is the one workflow ID of a business date's close. Temporal refuses a second run under it unless the last
// one failed, which makes the date the close's idempotency key.
func WorkflowID(businessDate string) string { return "daily-close-" + businessDate }

// DailyClose closes one business date (YYYY-MM-DD): it fetches the date's clearing file, validates it, posts each of
// its records to the ledger, expires the holds that ended by the close of the date, and computes the day's net. A
// rejected file fails the run, so a close with a corrected file can start a new one. A record-level exception (an
// unknown card, a force post) never fails the run. It never continues as new: the
// batch row matches runs by the run ID that starting the workflow returns.
func DailyClose(ctx workflow.Context, businessDate string) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		// shortcut: a close for a date network-sim never cuts retries until an operator terminates it, revisit with ResumeDay in M5.
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	var a *Activities
	var ref FileRef
	if err := workflow.ExecuteActivity(ctx, a.FetchFile, businessDate).Get(ctx, &ref); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(ctx, a.ValidateFile, ref).Get(ctx, nil); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(ctx, a.PostRecords, ref).Get(ctx, nil); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(ctx, a.ExpireHolds, businessDate).Get(ctx, nil); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ctx, a.ComputeNet, ref).Get(ctx, nil)
}
