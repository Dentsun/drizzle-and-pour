package transfer_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

const key = "settlement:2026-12-05"

// standIns replace the real activities under their registered names and record each call in order.
type standIns struct {
	calls []string
	// sign answers Sign(key, attempt); nil means it signs.
	sign func(key string, attempt int) error
	// awaits are Await's answers per key, in order; when they run out the transfer is confirmed.
	awaits map[string][]transfer.Outcome
	// finishes records each FinishResolve call as "<key> <cancel end>".
	finishes []string
}

func (s *standIns) register(env *testsuite.TestWorkflowEnvironment) {
	env.RegisterActivityWithOptions(func(_ context.Context, k string, attempt int) (transfer.Attempt, error) {
		s.calls = append(s.calls, fmt.Sprintf("Sign %s#%d", k, attempt))
		if s.sign != nil {
			if err := s.sign(k, attempt); err != nil {
				return transfer.Attempt{}, err
			}
		}
		return transfer.Attempt{Attempt: attempt, TxHash: fmt.Sprintf("0x%s-%d", k, attempt)}, nil
	}, activity.RegisterOptions{Name: "Sign"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string, attempt int) error {
		s.calls = append(s.calls, fmt.Sprintf("Submit %s#%d", k, attempt))
		return nil
	}, activity.RegisterOptions{Name: "Submit"})
	env.RegisterActivityWithOptions(func(_ context.Context, k string) (transfer.Outcome, error) {
		s.calls = append(s.calls, "Await "+k)
		if q := s.awaits[k]; len(q) > 0 {
			s.awaits[k] = q[1:]
			return q[0], nil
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
	env.RegisterActivityWithOptions(func(_ context.Context, k, cancelEnd string) error {
		s.finishes = append(s.finishes, k+" "+cancelEnd)
		return nil
	}, activity.RegisterOptions{Name: "FinishResolve"})
}

func run(t *testing.T, s *standIns) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	s.register(env)
	env.ExecuteWorkflow(transfer.Transfer, key)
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

func refused() error {
	return temporal.NewNonRetryableApplicationError("signer refused", transfer.ErrTypeRefused, nil)
}

func mismatch() error {
	return temporal.NewNonRetryableApplicationError("signer key reused", transfer.ErrTypeMismatch, nil)
}

func stuck() transfer.Outcome { return transfer.Outcome{Verdict: transfer.Stuck} }

func requireUnverified(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeUnverified {
		t.Fatalf("workflow error = %v, want an application error of type %s", err, transfer.ErrTypeUnverified)
	}
}

func TestTransferWorkflow_SignSubmitAwaitConfirm_InOrder(t *testing.T) {
	s := &standIns{}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "Confirm "+key)
}

func TestTransferWorkflow_Stuck_SignsNextAttemptSameIntent(t *testing.T) {
	s := &standIns{awaits: map[string][]transfer.Outcome{key: {stuck()}}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key,
		"Sign "+key+"#2", "Submit "+key+"#2", "Await "+key, "Confirm "+key)
}

func TestTransferWorkflow_Reverted_FailsWithoutCancel(t *testing.T) {
	s := &standIns{awaits: map[string][]transfer.Outcome{key: {{Verdict: transfer.Reverted, TxHash: "0xr", BlockNumber: 5, Confirmations: 10}}}}
	err := run(t, s)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != transfer.ErrTypeReverted {
		t.Fatalf("workflow error = %v, want an application error of type %s", err, transfer.ErrTypeReverted)
	}
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "Fail "+key)
}

func TestTransferWorkflow_Refused_RecordsRefusalThenRunsCancel(t *testing.T) {
	s := &standIns{sign: func(k string, _ int) error {
		if k == key {
			return refused()
		}
		return nil
	}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	c := "cancel:" + key
	expectCalls(t, s, "Sign "+key+"#1", "Refuse "+key, "Sign "+c+"#1", "Submit "+c+"#1", "Await "+c, "Confirm "+c)
}

func TestTransferWorkflow_MismatchOnFirstAttempt_RefusesThenRunsCancel(t *testing.T) {
	s := &standIns{sign: func(k string, _ int) error {
		if k == key {
			return mismatch()
		}
		return nil
	}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	c := "cancel:" + key
	expectCalls(t, s, "Sign "+key+"#1", "Refuse "+key, "Sign "+c+"#1", "Submit "+c+"#1", "Await "+c, "Confirm "+c)
}

func TestTransferWorkflow_MismatchAfterFirstAttempt_FailsWithoutCancel(t *testing.T) {
	s := &standIns{
		sign: func(_ string, attempt int) error {
			if attempt == 2 {
				return mismatch()
			}
			return nil
		},
		awaits: map[string][]transfer.Outcome{key: {stuck()}},
	}
	requireUnverified(t, run(t, s))
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "Sign "+key+"#2", "MarkUnverified "+key)
}

func TestTransferWorkflow_RefusedAfterFirstAttempt_FailsWithoutCancel(t *testing.T) {
	s := &standIns{
		sign: func(_ string, attempt int) error {
			if attempt == 2 {
				return refused()
			}
			return nil
		},
		awaits: map[string][]transfer.Outcome{key: {stuck()}},
	}
	requireUnverified(t, run(t, s))
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "Sign "+key+"#2", "MarkUnverified "+key)
}

func TestTransferWorkflow_CancelRefused_FailsWithoutSecondCancel(t *testing.T) {
	s := &standIns{sign: func(string, int) error { return refused() }}
	requireUnverified(t, run(t, s))
	c := "cancel:" + key
	expectCalls(t, s, "Sign "+key+"#1", "Refuse "+key, "Sign "+c+"#1", "MarkUnverified "+c)
}

func TestTransferWorkflow_AwaitUnverified_MarksThenFails(t *testing.T) {
	s := &standIns{awaits: map[string][]transfer.Outcome{key: {{Verdict: transfer.Unverified, Cause: "bad receipt"}}}}
	requireUnverified(t, run(t, s))
	expectCalls(t, s, "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "MarkUnverified "+key)
}

func TestTransferWorkflow_SignerUnavailable_Retries(t *testing.T) {
	fails := 2
	s := &standIns{sign: func(string, int) error {
		if fails > 0 {
			fails--
			return errors.New("signer unavailable")
		}
		return nil
	}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	expectCalls(t, s, "Sign "+key+"#1", "Sign "+key+"#1", "Sign "+key+"#1", "Submit "+key+"#1", "Await "+key, "Confirm "+key)
}

func TestResolve_CancelOutcomeMapsToFinishResolve(t *testing.T) {
	c := "cancel:" + key
	for _, tc := range []struct {
		name   string
		awaits []transfer.Outcome
		want   string
	}{
		{"the cancel confirms", nil, "confirmed"},
		{"the cancel reverts", []transfer.Outcome{{Verdict: transfer.Reverted, TxHash: "0xr", BlockNumber: 5, Confirmations: 10}}, "reverted"},
		{"the cancel ends unverified", []transfer.Outcome{{Verdict: transfer.Unverified, Cause: "nonce used"}}, "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &standIns{awaits: map[string][]transfer.Outcome{c: tc.awaits}}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			s.register(env)
			env.ExecuteWorkflow(transfer.Resolve, key)
			if !env.IsWorkflowCompleted() {
				t.Fatal("workflow did not complete")
			}
			if err := env.GetWorkflowError(); err != nil {
				t.Fatalf("workflow error = %v, want none: every cancel end is handed to FinishResolve", err)
			}
			if want := []string{key + " " + tc.want}; !slices.Equal(s.finishes, want) {
				t.Fatalf("FinishResolve calls = %v, want %v", s.finishes, want)
			}
			if slices.ContainsFunc(s.calls, func(call string) bool { return strings.Contains(call, " "+key+"#") }) {
				t.Fatalf("activities %v signed or sent the unverified transfer again", s.calls)
			}
		})
	}
}
