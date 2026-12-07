// Package transfer is the Transfer Temporal workflow and its activities: treasury's one way to move USDC on chain. An
// intent is stored with its nonce before anything is signed (Plan), every signature is stored before it is sent, and
// every step looks at the database and the chain before it acts, so a crash or a retry anywhere replays the same nonce
// and the same bytes, and the chain sees one transfer per intent (INV-7).
package transfer

import (
	"errors"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// TaskQueue is the queue treasury's worker polls for Transfer and its activities.
const TaskQueue = "treasury-transfer"

// Application error types the activities return and the workflow branches on.
const (
	// ErrTypeRefused is the signer's refusal (PermissionDenied).
	ErrTypeRefused = "refused"
	// ErrTypePending is Await's retryable "not final yet".
	ErrTypePending = "pending"
	// ErrTypeReverted is the workflow's own error after a mined transfer reverted.
	ErrTypeReverted = "reverted"
	// ErrTypeMismatch is a signer answer that does not fit the request: another transaction than asked for, or the
	// signer's KEY_REUSED. The workflow treats it like a refusal.
	ErrTypeMismatch = "mismatch"
	// ErrTypeUnverified is the workflow's own error after a transfer ended unverified.
	ErrTypeUnverified = "unverified"
)

const cancelPrefix = "cancel:"

// Transfer takes one stored intent to its final state. The workflow ID is the intent key, started with
// WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, so an intent runs once. A stuck attempt is signed again on the same nonce
// with higher fees. A signer refusal of the first attempt cancels the intent and runs the zero-value self-transfer
// that uses its nonce, under the key "cancel:<intent_key>"; a mismatched signer answer to the first attempt does too,
// since nothing of that attempt was stored or sent and leaving the nonce unused would block every later transfer. A
// refusal or mismatch of a later attempt, or of a cancel, ends the transfer unverified without a cancel: an earlier
// attempt may still be mined on that nonce. An Unverified verdict from Await ends it unverified too, and an unverified
// transfer is never signed or sent again.
func Transfer(ctx workflow.Context, intentKey string) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	// Each pending poll is a retry of one activity, so waiting for confirmations adds nothing to the history.
	awaitCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 5 * time.Second},
	})
	var a *Activities
	key, attempt := intentKey, 1
	for {
		err := workflow.ExecuteActivity(ctx, a.Sign, key, attempt).Get(ctx, nil)
		if (isType(err, ErrTypeRefused) || isType(err, ErrTypeMismatch)) && attempt == 1 && !strings.HasPrefix(key, cancelPrefix) {
			if err := workflow.ExecuteActivity(ctx, a.Refuse, key).Get(ctx, &key); err != nil {
				return err
			}
			continue
		}
		if isType(err, ErrTypeRefused) || isType(err, ErrTypeMismatch) {
			return unverified(ctx, key, err.Error())
		}
		if err != nil {
			return err
		}
		if err := workflow.ExecuteActivity(ctx, a.Submit, key, attempt).Get(ctx, nil); err != nil {
			return err
		}
		var o Outcome
		if err := workflow.ExecuteActivity(awaitCtx, a.Await, key).Get(ctx, &o); err != nil {
			return err
		}
		switch o.Verdict {
		case Stuck:
			attempt++
		case Reverted:
			if err := workflow.ExecuteActivity(ctx, a.Fail, key).Get(ctx, nil); err != nil {
				return err
			}
			return temporal.NewNonRetryableApplicationError("transfer "+key+" reverted", ErrTypeReverted, nil)
		case Unverified:
			return unverified(ctx, key, o.Cause)
		default:
			return workflow.ExecuteActivity(ctx, a.Confirm, key, o).Get(ctx, nil)
		}
	}
}

// Resolve runs the operator's cancel of an unverified transfer: the zero-value self-transfer "cancel:<intent_key>" on
// the transfer's nonce, then FinishResolve with how the cancel ended (confirmed, reverted or unverified). The workflow
// ID is "cancel:<intent_key>" under WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, so one transfer gets one cancel.
// FinishResolve moves the transfer out of cancelling on every path.
func Resolve(ctx workflow.Context, intentKey string) error {
	cancelEnd := Confirmed
	if err := Transfer(ctx, cancelPrefix+intentKey); err != nil {
		cancelEnd = Unverified
		if isType(err, ErrTypeReverted) {
			cancelEnd = Reverted
		}
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	var a *Activities
	return workflow.ExecuteActivity(ctx, a.FinishResolve, intentKey, cancelEnd).Get(ctx, nil)
}

// unverified marks the transfer unverified, with its event, and returns the run's final error.
func unverified(ctx workflow.Context, key, cause string) error {
	var a *Activities
	if err := workflow.ExecuteActivity(ctx, a.MarkUnverified, key).Get(ctx, nil); err != nil {
		return err
	}
	return temporal.NewNonRetryableApplicationError("transfer "+key+" unverified: "+cause, ErrTypeUnverified, nil)
}

func isType(err error, typ string) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && appErr.Type() == typ
}
