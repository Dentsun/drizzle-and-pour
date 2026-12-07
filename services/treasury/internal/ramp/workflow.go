package ramp

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Ramp takes one stored order to confirmed: RampDebit, RampPostOut, RampSend, RampAwait, RampFinish. The workflow ID is
// the order key, started with WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY: a run that ends with ErrTypeFailed
// (the third counted failure) lets an operator's re-arm start a new run under the same key, and a completed run can
// never start again.
func Ramp(ctx workflow.Context, key string) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	// Each "not final yet" is a retry of one activity, so waiting for confirmations adds nothing to the history.
	awaitCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 5 * time.Second},
	})
	var a *Activities
	for _, step := range []any{a.RampDebit, a.RampPostOut, a.RampSend} {
		if err := workflow.ExecuteActivity(ctx, step, key).Get(ctx, nil); err != nil {
			return err
		}
	}
	var txHash string
	if err := workflow.ExecuteActivity(awaitCtx, a.RampAwait, key).Get(ctx, &txHash); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ctx, a.RampFinish, key, txHash).Get(ctx, nil)
}
