// Package dayclose is the DailyClose Temporal workflow and its activities. It is not named workflow so it does not
// shadow the SDK's workflow package.
package dayclose

import (
	"errors"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
)

// TaskQueue is the queue pour's worker polls for DailyClose and its activities.
const TaskQueue = "pour-daily-close"

// ResumeSignal is the signal ResumeDay and RetrySettlement send to a blocked DailyClose: re-run the blocked step's
// checks. Its payload is the batch's transfer intent key; a key of a later settlement intent of the date is an
// operator's retry, which the run sends.
const ResumeSignal = "resume"

// WorkflowID is the one workflow ID of a business date's close. Temporal refuses a second run under it unless the last
// one failed, which makes the date the close's idempotency key.
func WorkflowID(businessDate string) string { return "daily-close-" + businessDate }

var closeActivityOptions = workflow.ActivityOptions{
	StartToCloseTimeout: time.Minute,
	// shortcut: a close for a date network-sim never cuts retries until an operator terminates the run; give it a blocked state if that happens outside tests.
	RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
}

// DailyClose closes one business date (YYYY-MM-DD): it fetches the date's clearing file, validates it, posts each of
// its records to the ledger, expires the holds that ended by the close of the date and computes the day's net. Then it
// settles: it checks the network's advice, makes sure treasury holds the net, pays it under settlement:<date>, posts it
// once the transfer confirms, waits a bounded time for the network to confirm it, and runs recon. A zero net pays
// nothing; a negative one is only recorded as receivable. After a failed or cancelled transfer, an operator's
// RetrySettlement resumes the run with the next intent, settlement:<date>:<n>, which pays the same net to the same
// address; the posting stays stl:<date>, so the day is posted once.
//
// A rejected file fails the run, so a close with a corrected file can start a new one. Every other problem (an unknown
// card, an advice mismatch, a failed Ramp order, a failed, cancelled or unverified transfer) blocks the batch and waits for ResumeSignal, then checks
// again; a blocked run never completes, because a completed run can never restart. It never continues as new: the batch row matches
// runs by the run ID that starting the workflow returns.
func DailyClose(ctx workflow.Context, businessDate string) error {
	ctx = workflow.WithActivityOptions(ctx, closeActivityOptions)
	// Polling steps wait by failing retryably, so the history holds one activity however long the wait.
	polling := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second},
	})
	resume := workflow.GetSignalChannel(ctx, ResumeSignal)
	// A resume sent before a block became visible must not approve it: each check drops what is buffered, so several
	// resumes in one wait make one re-check.
	drain := func() {
		for resume.ReceiveAsync(nil) {
		}
	}
	// laterIntent drains like drain and returns the newest resume payload that names a later settlement intent of this
	// date than current, or "". A resume without a key decodes to "".
	laterIntent := func(current string) string {
		_, best, _ := settlementkey.Parse(current)
		var later string
		for {
			var key string
			if !resume.ReceiveAsync(&key) {
				return later
			}
			if d, n, ok := settlementkey.Parse(key); ok && d == businessDate && n > best {
				later, best = key, n
			}
		}
	}
	wait := func() error { return workflow.Await(ctx, func() bool { return resume.Len() > 0 }) }
	run := func(c workflow.Context, activity, in, out any) error {
		return workflow.ExecuteActivity(c, activity, in).Get(c, out)
	}

	var a *Activities
	var ref FileRef
	if err := run(ctx, a.FetchFile, businessDate, &ref); err != nil {
		return err
	}
	if err := run(ctx, a.ValidateFile, ref, nil); err != nil {
		return err
	}
	drain()
	if err := run(ctx, a.PostRecords, ref, nil); err != nil {
		return err
	}
	if err := run(ctx, a.ExpireHolds, businessDate, nil); err != nil {
		return err
	}
	var net Net
	if err := run(ctx, a.ComputeNet, ref, &net); err != nil {
		return err
	}
	for net.Blocked {
		if err := wait(); err != nil {
			return err
		}
		drain()
		if err := run(ctx, a.ReopenUnknownCards, ref, nil); err != nil {
			return err
		}
		if err := run(ctx, a.PostRecords, ref, nil); err != nil {
			return err
		}
		if err := run(ctx, a.ComputeNet, ref, &net); err != nil {
			return err
		}
	}

	var advice Advice
	for {
		drain()
		if err := run(ctx, a.CheckAdvice, businessDate, &advice); err != nil {
			return err
		}
		if advice.Matches {
			break
		}
		if err := wait(); err != nil {
			return err
		}
	}

	recon := ReconInput{Key: "recon:" + businessDate, BusinessDate: businessDate}
	switch {
	case net.NetMinor == 0:
		if err := run(ctx, a.FinishWithoutTransfer, businessDate, nil); err != nil {
			return err
		}
		return run(ctx, a.RunRecon, recon, nil)
	case net.NetMinor < 0:
		if err := run(ctx, a.MarkReceivable, businessDate, nil); err != nil {
			return err
		}
		return run(ctx, a.RunRecon, recon, nil)
	}

	// shortcut: Rearm lives in this run's state, so a new close run for the date starts at 0 and cannot re-arm treasury's
	// order until it passes the old run's count; a blocked run never completes, so this needs an operator to terminate
	// it. Read the count back from treasury if a date ever needs a second run.
	liquidity := LiquidityInput{Key: "liq:" + businessDate, BusinessDate: businessDate, NetMinor: net.NetMinor}
	for {
		drain()
		err := run(polling, a.EnsureLiquidity, liquidity, nil)
		if !isType(err, ErrTypeRampFailed) {
			if err != nil {
				return err
			}
			break
		}
		// The batch stays blocked while a re-armed order works, so a resume can arrive then; only one sent after this
		// failure re-arms it again.
		drain()
		if err := wait(); err != nil {
			return err
		}
		liquidity.Rearm++
	}
	intent := "settlement:" + businessDate
	send := func() error {
		return run(ctx, a.SendSettlement, SendInput{Key: intent, BusinessDate: businessDate, To: advice.SettlementAddress, NetMinor: net.NetMinor}, nil)
	}
	if err := send(); err != nil {
		return err
	}
	var transfer TransferResult
	for {
		if later := laterIntent(intent); later != "" {
			intent = later
			if err := send(); err != nil {
				return err
			}
		}
		if err := run(polling, a.WaitTransfer, TransferInput{Key: intent, BusinessDate: businessDate}, &transfer); err != nil {
			return err
		}
		if !transfer.Failed && !transfer.Unverified && !transfer.Cancelled {
			break
		}
		block := a.BlockTransferFailed
		switch {
		case transfer.Unverified:
			block = a.BlockTransferUnverified
		case transfer.Cancelled:
			block = a.BlockTransferCancelled
		}
		if err := run(ctx, block, businessDate, nil); err != nil {
			return err
		}
		if err := wait(); err != nil {
			return err
		}
	}
	post := PostInput{Key: "stl:" + businessDate, BusinessDate: businessDate, NetMinor: net.NetMinor, IntentKey: intent, TxHash: transfer.TxHash}
	if err := run(ctx, a.PostSettlement, post, nil); err != nil {
		return err
	}
	if err := run(polling, a.ConfirmSettled, ConfirmInput{BusinessDate: businessDate, Since: workflow.Now(ctx)}, nil); err != nil {
		return err
	}
	return run(ctx, a.RunRecon, recon, nil)
}

func isType(err error, typ string) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && appErr.Type() == typ
}
