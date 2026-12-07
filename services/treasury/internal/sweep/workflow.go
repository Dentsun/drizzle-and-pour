// Package sweep is the Sweep Temporal workflow and its activities: it moves a credited deposit's full amount, dust
// included, from its deposit address to treasury. The deposit key signs an EIP-3009 authorization, and treasury submits
// transferWithAuthorization through the Transfer loop and pays the gas, so a deposit address never needs ether. The
// sweep is posted to the ledger only once the authorization is used on chain at the confirmed height.
package sweep

import (
	"context"
	"errors"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// IntentKey is the sweep's key for a deposit ref ("<tx_hash>:<log_index>"): its workflow ID, its transfer's intent key
// and, hashed, its authorization nonce.
func IntentKey(ref string) string { return "sweep:" + ref }

// Starter starts a workflow; client.Client satisfies it.
type Starter interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
}

// Start starts the deposit's Sweep under its intent key with REJECT_DUPLICATE, so a deposit is swept by one run; a run
// already started or finished counts as started.
func Start(ctx context.Context, wf Starter, taskQueue, ref string) error {
	_, err := wf.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: IntentKey(ref), TaskQueue: taskQueue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, Sweep, ref)
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &started) {
		return nil
	}
	return err
}

// Sweep prepares the authorization and the treasury transaction, runs Transfer inline (one workflow per key, so the
// intent runs once, INV-7), then posts. A reverted transfer still goes on to FinishSweep: someone else may have
// submitted the same authorization first, and the funds then arrived all the same.
func Sweep(ctx workflow.Context, ref string) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	// "Not confirmed yet" is a retry of one activity, so waiting adds nothing to the history.
	finishCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 5 * time.Second},
	})
	var a *Activities
	var p PrepareResult
	if err := workflow.ExecuteActivity(ctx, a.PrepareSweep, ref).Get(ctx, &p); err != nil {
		return err
	}
	if p.Transfer {
		if err := transfer.Transfer(ctx, IntentKey(ref)); err != nil && !reverted(err) {
			return err
		}
	}
	return workflow.ExecuteActivity(finishCtx, a.FinishSweep, ref).Get(ctx, nil)
}

func reverted(err error) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && appErr.Type() == transfer.ErrTypeReverted
}
