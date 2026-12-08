package sweep_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

const ref = "0xabc:3"

var key = sweep.IntentKey(ref)

// standIns replace the sweep's and the transfer's activities under their registered names and record each call.
type standIns struct {
	calls []string
	// prepare is PrepareSweep's answer.
	prepare sweep.PrepareResult
	// sign answers Sign(key); nil means it signs.
	sign func(key string) error
	// await answers Await(key); nil means confirmed.
	await func(key string) (transfer.Outcome, error)
	// finish is FinishSweep's answer.
	finish error
}

func (s *standIns) register(env *testsuite.TestWorkflowEnvironment) {
	env.RegisterActivityWithOptions(func(_ context.Context, r string) (sweep.PrepareResult, error) {
		s.calls = append(s.calls, "PrepareSweep "+r)
		return s.prepare, nil
	}, activity.RegisterOptions{Name: "PrepareSweep"})
	env.RegisterActivityWithOptions(func(_ context.Context, r string) error {
		s.calls = append(s.calls, "FinishSweep "+r)
		return s.finish
	}, activity.RegisterOptions{Name: "FinishSweep"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string, attempt int) (transfer.Attempt, error) {
		s.calls = append(s.calls, "Sign "+k)
		if s.sign != nil {
			if err := s.sign(k); err != nil {
				return transfer.Attempt{}, err
			}
		}
		return transfer.Attempt{Attempt: attempt, TxHash: fmt.Sprintf("0x%s-%d", k, attempt)}, nil
	}, activity.RegisterOptions{Name: "Sign"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string, _ int) error {
		s.calls = append(s.calls, "Submit "+k)
		return nil
	}, activity.RegisterOptions{Name: "Submit"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string) (transfer.Outcome, error) {
		s.calls = append(s.calls, "Await "+k)
		if s.await != nil {
			return s.await(k)
		}
		return transfer.Outcome{Verdict: transfer.Confirmed, TxHash: "0xmined", BlockNumber: 10, Confirmations: 10}, nil
	}, activity.RegisterOptions{Name: "Await"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string, _ transfer.Outcome) error {
		s.calls = append(s.calls, "Confirm "+k)
		return nil
	}, activity.RegisterOptions{Name: "Confirm"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string) error {
		s.calls = append(s.calls, "Fail "+k)
		return nil
	}, activity.RegisterOptions{Name: "Fail"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string) (string, error) {
		s.calls = append(s.calls, "Refuse "+k)
		return "cancel:" + k, nil
	}, activity.RegisterOptions{Name: "Refuse"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string) error {
		s.calls = append(s.calls, "MarkUnverified "+k)
		return nil
	}, activity.RegisterOptions{Name: "MarkUnverified"})
}

func run(t *testing.T, s *standIns) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	s.register(env)
	env.ExecuteWorkflow(sweep.Sweep, ref)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	return env.GetWorkflowError()
}

func expectCalls(t *testing.T, s *standIns, want ...string) {
	t.Helper()
	if !slices.Equal(s.calls, want) {
		t.Fatalf("activities =\n  %v\nwant\n  %v", s.calls, want)
	}
}

func TestSweepWorkflow_PrepareTransferFinish_InOrder(t *testing.T) {
	s := &standIns{prepare: sweep.PrepareResult{Transfer: true}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	expectCalls(t, s, "PrepareSweep "+ref, "Sign "+key, "Submit "+key, "Await "+key, "Confirm "+key, "FinishSweep "+ref)
}

func TestSweepWorkflow_TransferReverted_StillFinishes(t *testing.T) {
	s := &standIns{prepare: sweep.PrepareResult{Transfer: true}, await: func(string) (transfer.Outcome, error) {
		return transfer.Outcome{Verdict: transfer.Reverted, TxHash: "0xr", BlockNumber: 5, Confirmations: 10}, nil
	}}
	if err := run(t, s); err != nil {
		t.Fatalf("a reverted sweep whose authorization was used elsewhere: %v, want FinishSweep to decide", err)
	}
	expectCalls(t, s, "PrepareSweep "+ref, "Sign "+key, "Submit "+key, "Await "+key, "Fail "+key, "FinishSweep "+ref)
}

func TestSweepWorkflow_TransferRefused_FinishFailsWithoutPosting(t *testing.T) {
	s := &standIns{
		prepare: sweep.PrepareResult{Transfer: true},
		sign: func(k string) error {
			if k == key {
				return temporal.NewNonRetryableApplicationError("signer refused", transfer.ErrTypeRefused, nil)
			}
			return nil
		},
		finish: temporal.NewNonRetryableApplicationError("authorization unused and the transfer cancelled", "not_swept", nil),
	}
	if err := run(t, s); err == nil {
		t.Fatal("workflow succeeded, want FinishSweep's refusal to end it")
	}
	c := "cancel:" + key
	expectCalls(t, s, "PrepareSweep "+ref, "Sign "+key, "Refuse "+key, "Sign "+c, "Submit "+c, "Await "+c, "Confirm "+c, "FinishSweep "+ref)
}

func TestSweepWorkflow_TransferForeign_NoFinish(t *testing.T) {
	s := &standIns{prepare: sweep.PrepareResult{Transfer: true}, await: func(string) (transfer.Outcome, error) {
		return transfer.Outcome{Verdict: transfer.Unverified, Cause: "nonce used by another transaction"}, nil
	}}
	if err := run(t, s); err == nil {
		t.Fatal("workflow succeeded, want the foreign nonce to fail it")
	}
	expectCalls(t, s, "PrepareSweep "+ref, "Sign "+key, "Submit "+key, "Await "+key, "MarkUnverified "+key)
}

func TestSweepWorkflow_AuthorizationAlreadyUsed_SkipsTransfer(t *testing.T) {
	s := &standIns{prepare: sweep.PrepareResult{Transfer: false}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	expectCalls(t, s, "PrepareSweep "+ref, "FinishSweep "+ref)
}
