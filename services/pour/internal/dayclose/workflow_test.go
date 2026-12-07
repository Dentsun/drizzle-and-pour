package dayclose_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
)

const (
	date    = "2026-12-05"
	netPaid = int64(1250)
	address = "0x00000000000000000000000000000000000000a4"
	txHash  = "0xfeed"
)

// The steps after the net of a day that pays: advice, liquidity, payment, posting, network confirmation, recon.
var settleSteps = []string{"CheckAdvice", "EnsureLiquidity", "SendSettlement", "WaitTransfer", "PostSettlement", "ConfirmSettled", "RunRecon"}

var closeSteps = append([]string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet"}, settleSteps...)

// stand-ins replace the real activities under their registered names and record each call in order. keys records
// every idempotency key the workflow passed, in order. The zero value fails nothing; newStandIns pays netPaid.
type standIns struct {
	calls       []string
	keys        []string
	fetchFails  int
	validate    error
	validated   dayclose.FileRef
	postFails   int
	posted      dayclose.FileRef
	expiredFor  string
	expireFails int
	netFor      dayclose.FileRef
	netFails    int

	net                dayclose.Net
	unknownCard        bool     // ComputeNet answers blocked while set
	adviceMismatch     bool     // CheckAdvice answers a mismatch while set
	liquidityShort     int      // EnsureLiquidity fails retryably this many times
	liquidity          []string // then answers these in order: "failed" (ramp_failed, non-retryable) or "pending" (retryable)
	rearms             []int32  // the Rearm of every EnsureLiquidity call
	sendFails          int      // SendSettlement fails this many times after treasury stored the intent
	sends              []dayclose.SendInput
	transferPending    int                                // WaitTransfer fails retryably this many times
	transferFailed     bool                               // WaitTransfer answers failed while set
	transferUnverified bool                               // WaitTransfer answers unverified while set
	transferCancelled  bool                               // WaitTransfer answers cancelled while set
	waits              map[string]dayclose.TransferResult // WaitTransfer's answer per intent key, before the flags above
	waitKeys           []string
	posts              []dayclose.PostInput
	unconfirmed        bool
	confirmSince       time.Time
}

func newStandIns() *standIns { return &standIns{net: dayclose.Net{NetMinor: netPaid}} }

func (s *standIns) register(env *testsuite.TestWorkflowEnvironment) {
	reg := func(name string, fn any) { env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name}) }
	reg("FetchFile", func(_ context.Context, d string) (dayclose.FileRef, error) {
		s.calls = append(s.calls, "FetchFile")
		if s.fetchFails > 0 {
			s.fetchFails--
			return dayclose.FileRef{}, errors.New("network-sim answered 404")
		}
		return dayclose.FileRef{FileID: "file-1", BusinessDate: d, SHA256: "abc"}, nil
	})
	reg("ValidateFile", func(_ context.Context, ref dayclose.FileRef) error {
		s.calls = append(s.calls, "ValidateFile")
		s.validated = ref
		return s.validate
	})
	reg("PostRecords", func(_ context.Context, ref dayclose.FileRef) error {
		s.calls = append(s.calls, "PostRecords")
		s.posted = ref
		if s.postFails > 0 {
			s.postFails--
			return errors.New("ledger unavailable")
		}
		return nil
	})
	reg("ExpireHolds", func(_ context.Context, d string) error {
		s.calls = append(s.calls, "ExpireHolds")
		s.expiredFor = d
		if s.expireFails > 0 {
			s.expireFails--
			return errors.New("ledger unavailable")
		}
		return nil
	})
	reg("ComputeNet", func(_ context.Context, ref dayclose.FileRef) (dayclose.Net, error) {
		s.calls = append(s.calls, "ComputeNet")
		s.netFor = ref
		if s.netFails > 0 {
			s.netFails--
			return dayclose.Net{}, errors.New("database unavailable")
		}
		if s.unknownCard {
			return dayclose.Net{Blocked: true}, nil
		}
		return s.net, nil
	})
	reg("ReopenUnknownCards", func(_ context.Context, _ dayclose.FileRef) error {
		s.calls = append(s.calls, "ReopenUnknownCards")
		return nil
	})
	reg("CheckAdvice", func(_ context.Context, _ string) (dayclose.Advice, error) {
		s.calls = append(s.calls, "CheckAdvice")
		if s.adviceMismatch {
			return dayclose.Advice{NetMinor: s.net.NetMinor + 1, SettlementAddress: address}, nil
		}
		return dayclose.Advice{NetMinor: s.net.NetMinor, SettlementAddress: address, Matches: true}, nil
	})
	reg("FinishWithoutTransfer", func(_ context.Context, _ string) error {
		s.calls = append(s.calls, "FinishWithoutTransfer")
		return nil
	})
	reg("MarkReceivable", func(_ context.Context, _ string) error {
		s.calls = append(s.calls, "MarkReceivable")
		return nil
	})
	reg("EnsureLiquidity", func(_ context.Context, in dayclose.LiquidityInput) error {
		s.calls, s.keys = append(s.calls, "EnsureLiquidity"), append(s.keys, in.Key)
		s.rearms = append(s.rearms, in.Rearm)
		if s.liquidityShort > 0 {
			s.liquidityShort--
			return errors.New("treasury is short")
		}
		if len(s.liquidity) == 0 {
			return nil
		}
		answer := s.liquidity[0]
		s.liquidity = s.liquidity[1:]
		if answer == "failed" {
			return temporal.NewNonRetryableApplicationError("ramp order failed", dayclose.ErrTypeRampFailed, nil)
		}
		return errors.New("ramp order in progress")
	})
	reg("SendSettlement", func(_ context.Context, in dayclose.SendInput) error {
		s.calls, s.keys = append(s.calls, "SendSettlement"), append(s.keys, in.Key)
		s.sends = append(s.sends, in)
		if s.sendFails > 0 {
			s.sendFails--
			return errors.New("reply lost after treasury stored the intent")
		}
		return nil
	})
	reg("WaitTransfer", func(_ context.Context, in dayclose.TransferInput) (dayclose.TransferResult, error) {
		s.calls, s.waitKeys = append(s.calls, "WaitTransfer"), append(s.waitKeys, in.Key)
		if r, ok := s.waits[in.Key]; ok {
			return r, nil
		}
		if s.transferPending > 0 {
			s.transferPending--
			return dayclose.TransferResult{}, errors.New("transfer submitted, not confirmed yet")
		}
		if s.transferFailed {
			return dayclose.TransferResult{Failed: true}, nil
		}
		if s.transferUnverified {
			return dayclose.TransferResult{Unverified: true}, nil
		}
		if s.transferCancelled {
			return dayclose.TransferResult{Cancelled: true}, nil
		}
		return dayclose.TransferResult{TxHash: txHash}, nil
	})
	reg("BlockTransferFailed", func(_ context.Context, _ string) error {
		s.calls = append(s.calls, "BlockTransferFailed")
		return nil
	})
	reg("BlockTransferUnverified", func(_ context.Context, _ string) error {
		s.calls = append(s.calls, "BlockTransferUnverified")
		return nil
	})
	reg("BlockTransferCancelled", func(_ context.Context, _ string) error {
		s.calls = append(s.calls, "BlockTransferCancelled")
		return nil
	})
	reg("PostSettlement", func(_ context.Context, in dayclose.PostInput) error {
		s.calls, s.keys = append(s.calls, "PostSettlement"), append(s.keys, in.Key)
		s.posts = append(s.posts, in)
		return nil
	})
	reg("ConfirmSettled", func(_ context.Context, in dayclose.ConfirmInput) (bool, error) {
		s.calls = append(s.calls, "ConfirmSettled")
		s.confirmSince = in.Since
		return !s.unconfirmed, nil
	})
	reg("RunRecon", func(_ context.Context, in dayclose.ReconInput) error {
		s.calls, s.keys = append(s.calls, "RunRecon"), append(s.keys, in.Key)
		return nil
	})
}

// start runs DailyClose to its end; setup may register delayed callbacks first.
func start(t *testing.T, s *standIns, setup func(*testsuite.TestWorkflowEnvironment)) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	s.register(env)
	if setup != nil {
		setup(env)
	}
	env.ExecuteWorkflow(dayclose.DailyClose, date)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	return env
}

func run(t *testing.T, s *standIns) error {
	t.Helper()
	return start(t, s, nil).GetWorkflowError()
}

// waitsForResume proves the run is still waiting an hour in: check sees the calls made so far, then the run is
// cancelled, because a blocked run never ends on its own.
func waitsForResume(t *testing.T, s *standIns, check func()) {
	t.Helper()
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			check()
			env.CancelWorkflow()
		}, time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want cancelled while it waited", err)
	}
}

// resumeAfter changes the stand-ins an hour in, then sends the resume signal.
func resumeAfter(t *testing.T, s *standIns, change func()) error {
	t.Helper()
	return start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			change()
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, time.Hour)
	}).GetWorkflowError()
}

func requireCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("activities = %v, want %v", got, want)
	}
}

func joined(parts ...[]string) []string { return slices.Concat(parts...) }

func TestDailyClose_BadTotal_RejectsAndPostsNothing(t *testing.T) {
	s := &standIns{validate: temporal.NewNonRetryableApplicationError("clearing file file-1 rejected: totals", "bad_file", nil)}
	err := run(t, s)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != "bad_file" {
		t.Fatalf("workflow error = %v, want an application error of type bad_file", err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile")
}

func TestDailyClose_GoodFile_RunsEveryStepInOrder(t *testing.T) {
	s := newStandIns()
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, closeSteps...)
	want := dayclose.FileRef{FileID: "file-1", BusinessDate: date, SHA256: "abc"}
	if s.validated != want {
		t.Fatalf("ValidateFile got %+v, want the FileRef FetchFile returned, %+v", s.validated, want)
	}
	if s.posted != want {
		t.Fatalf("PostRecords got %+v, want the FileRef FetchFile returned, %+v", s.posted, want)
	}
}

func TestDailyClose_GoodFile_ExpiresHoldsForTheDateThenComputesTheNet(t *testing.T) {
	s := newStandIns()
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if s.expiredFor != date {
		t.Fatalf("ExpireHolds got %q, want the business date %q", s.expiredFor, date)
	}
	if want := (dayclose.FileRef{FileID: "file-1", BusinessDate: date, SHA256: "abc"}); s.netFor != want {
		t.Fatalf("ComputeNet got %+v, want the FileRef FetchFile returned, %+v", s.netFor, want)
	}
}

func TestDailyClose_ExpiryFails_RetriedBeforeTheNet(t *testing.T) {
	s := newStandIns()
	s.expireFails = 1
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ExpireHolds", "ComputeNet"}, settleSteps)...)
}

func TestDailyClose_NetFails_RetriedUntilItSucceeds(t *testing.T) {
	s := newStandIns()
	s.netFails = 1
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "ComputeNet"}, settleSteps)...)
}

func TestDailyClose_PostingFails_RetriedUntilItSucceeds(t *testing.T) {
	s := newStandIns()
	s.postFails = 1
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "ValidateFile", "PostRecords", "PostRecords", "ExpireHolds", "ComputeNet"}, settleSteps)...)
}

func TestDailyClose_FileNotCutYet_RetriesUntilItExists(t *testing.T) {
	s := newStandIns()
	s.fetchFails = 2
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "FetchFile"}, closeSteps)...)
}

func TestDailyClose_AdviceMatches_SettlesThenRecon(t *testing.T) {
	s := newStandIns()
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, closeSteps...)
	if want := []string{"liq:" + date, "settlement:" + date, "stl:" + date, "recon:" + date}; !slices.Equal(s.keys, want) {
		t.Fatalf("keys = %v, want %v", s.keys, want)
	}
	if want := (dayclose.SendInput{Key: "settlement:" + date, BusinessDate: date, To: address, NetMinor: netPaid}); s.sends[0] != want {
		t.Fatalf("SendSettlement got %+v, want %+v", s.sends[0], want)
	}
	want := dayclose.PostInput{Key: "stl:" + date, BusinessDate: date, NetMinor: netPaid, IntentKey: "settlement:" + date, TxHash: txHash}
	if s.posts[0] != want {
		t.Fatalf("PostSettlement got %+v, want %+v", s.posts[0], want)
	}
}

func TestDailyClose_PostsOnlyAfterTransferConfirmed(t *testing.T) {
	s := newStandIns()
	s.transferPending = 2
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice", "EnsureLiquidity",
		"SendSettlement", "WaitTransfer", "WaitTransfer", "WaitTransfer", "PostSettlement", "ConfirmSettled", "RunRecon")
	if s.posts[0].TxHash != txHash {
		t.Fatalf("posted with tx hash %q, want the confirmed transfer's %q", s.posts[0].TxHash, txHash)
	}
}

func TestDailyClose_RetryAfterSendSettlement_OneTransfer(t *testing.T) {
	s := newStandIns()
	s.sendFails = 1
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if len(s.sends) != 2 || s.sends[0] != s.sends[1] || s.sends[0].Key != "settlement:"+date {
		t.Fatalf("SendSettlement calls = %+v, want the same settlement:%s request twice", s.sends, date)
	}
	if n := countIn(s.calls, "SendSettlement"); n != 2 {
		t.Fatalf("%d SendSettlement calls, want 2 (one retry)", n)
	}
}

// A failed Ramp order stops the close until an operator resumes; each resume re-arms the order once, by asking again
// with the next rearm count.
func TestRamp_ResumeAfterFailed_RearmsOnce(t *testing.T) {
	s := newStandIns()
	s.liquidity = []string{"failed", "failed"}
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			if !slices.Equal(s.rearms, []int32{0}) {
				t.Errorf("rearms before the first resume = %v, want one call with 0 and a wait", s.rearms)
			}
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, time.Hour)
		env.RegisterDelayedCallback(func() {
			if !slices.Equal(s.rearms, []int32{0, 1}) {
				t.Errorf("rearms before the second resume = %v, want 0 then 1 and a wait", s.rearms)
			}
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, 2*time.Hour)
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.rearms, []int32{0, 1, 2}) {
		t.Fatalf("rearms = %v, want 0, 1, 2: one more per resume", s.rearms)
	}
	requireCalls(t, s.calls, joined(closeSteps[:7], []string{"EnsureLiquidity", "EnsureLiquidity"}, settleSteps[2:])...)
}

// A resume sent while the re-armed order is still working (the batch stays blocked, so ResumeDay accepts it: a double
// click, or a retry after a lost reply) must not re-arm the order again when it fails again.
func TestRamp_ResumeDuringRearmedOrder_DoesNotApproveTheNextFailure(t *testing.T) {
	s := newStandIns()
	s.liquidity = []string{"failed", "pending", "pending", "pending", "pending", "pending", "pending", "pending", "failed"}
	waitsAfter := func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, nil) }, time.Hour)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, nil) }, time.Hour+10*time.Second)
		env.RegisterDelayedCallback(func() {
			if len(s.liquidity) != 0 {
				t.Errorf("%d scripted answers left, want the second failure reached", len(s.liquidity))
			}
			for _, r := range s.rearms[1:] {
				if r != 1 {
					t.Errorf("rearms = %v, want 1 after the first failure and no re-arm without a resume after the second", s.rearms)
					break
				}
			}
			env.CancelWorkflow()
		}, 3*time.Hour)
	}
	env := start(t, s, waitsAfter)
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting for a new resume after the second failure", err)
	}
}

func TestDailyClose_AdviceMismatch_BlocksAndPaysNothing(t *testing.T) {
	s := newStandIns()
	s.adviceMismatch = true
	waitsForResume(t, s, func() {
		requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice")
	})
}

func TestDailyClose_ResumeAfterAdviceFixed_Settles(t *testing.T) {
	s := newStandIns()
	s.adviceMismatch = true
	if err := resumeAfter(t, s, func() { s.adviceMismatch = false }); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice"}, settleSteps)...)
}

func TestDailyClose_ResumeWhileStillMismatched_BlocksAgain(t *testing.T) {
	s := newStandIns()
	s.adviceMismatch = true
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, nil) }, time.Hour)
		env.RegisterDelayedCallback(func() {
			requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice", "CheckAdvice")
			env.CancelWorkflow()
		}, 2*time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting after the second check", err)
	}
}

func TestDailyClose_UnknownCard_WaitsForResume(t *testing.T) {
	s := newStandIns()
	s.unknownCard = true
	if err := resumeAfter(t, s, func() {
		requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet")
		s.unknownCard = false
	}); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, joined([]string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet",
		"ReopenUnknownCards", "PostRecords", "ComputeNet"}, settleSteps)...)
}

func TestDailyClose_TransferFailed_Blocks(t *testing.T) {
	s := newStandIns()
	s.transferFailed = true
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
				"EnsureLiquidity", "SendSettlement", "WaitTransfer", "BlockTransferFailed")
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, time.Hour)
		env.RegisterDelayedCallback(func() {
			requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
				"EnsureLiquidity", "SendSettlement", "WaitTransfer", "BlockTransferFailed", "WaitTransfer", "BlockTransferFailed")
			env.CancelWorkflow()
		}, 2*time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting on the failed transfer", err)
	}
	if len(s.sends) != 1 {
		t.Fatalf("%d SendSettlement calls, want 1: a failed transfer is never sent again", len(s.sends))
	}
}

func TestDailyClose_UnverifiedTransfer_BlocksDay(t *testing.T) {
	s := newStandIns()
	s.transferUnverified = true
	blocked := []string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
		"EnsureLiquidity", "SendSettlement", "WaitTransfer", "BlockTransferUnverified"}
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			requireCalls(t, s.calls, blocked...)
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, time.Hour)
		env.RegisterDelayedCallback(func() {
			requireCalls(t, s.calls, joined(blocked, []string{"WaitTransfer", "BlockTransferUnverified"})...)
			env.CancelWorkflow()
		}, 2*time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting on the unverified transfer", err)
	}
	if len(s.sends) != 1 {
		t.Fatalf("%d SendSettlement calls, want 1: an unverified transfer is never sent again", len(s.sends))
	}
}

func TestDailyClose_Shortfall_OneExceptionThenSettles(t *testing.T) {
	s := newStandIns()
	s.liquidityShort = 3
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
		"EnsureLiquidity", "EnsureLiquidity", "EnsureLiquidity", "EnsureLiquidity", "SendSettlement", "WaitTransfer",
		"PostSettlement", "ConfirmSettled", "RunRecon")
}

func TestDailyClose_NetZero_SkipsSettlement(t *testing.T) {
	s := &standIns{}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
		"FinishWithoutTransfer", "RunRecon")
	if want := []string{"recon:" + date}; !slices.Equal(s.keys, want) {
		t.Fatalf("keys = %v, want only %v", s.keys, want)
	}
}

func TestDailyClose_NegativeNet_Receivable(t *testing.T) {
	s := &standIns{net: dayclose.Net{NetMinor: -300}}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
		"MarkReceivable", "RunRecon")
	if want := []string{"recon:" + date}; !slices.Equal(s.keys, want) {
		t.Fatalf("keys = %v, want only %v", s.keys, want)
	}
}

func TestDailyClose_NetworkUnconfirmed_ExceptionThenRecon(t *testing.T) {
	s := newStandIns()
	s.unconfirmed = true
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, closeSteps...)
	if s.confirmSince.IsZero() {
		t.Fatal("ConfirmSettled got no start time to count its timeout from")
	}
}

func TestDailyClose_StaleResumeDoesNotPreapproveALaterBlock(t *testing.T) {
	s := newStandIns()
	s.liquidityShort = 3 // retried at about 1s, 3s and 7s
	s.transferFailed = true
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			if countIn(s.calls, "SendSettlement") != 0 {
				t.Error("the resume was not sent during the liquidity wait")
			}
			env.SignalWorkflow(dayclose.ResumeSignal, nil)
		}, 2*time.Second)
		env.RegisterDelayedCallback(func() {
			if n := countIn(s.calls, "WaitTransfer"); n != 1 {
				t.Errorf("%d WaitTransfer calls, want 1: the earlier resume re-checked the failed transfer", n)
			}
			env.CancelWorkflow()
		}, time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting on the failed transfer", err)
	}
}

func TestDailyClose_RetryKeySignal_SendsNewIntentAndPostsIt(t *testing.T) {
	s := newStandIns()
	first, retry := "settlement:"+date, "settlement:"+date+":2"
	s.waits = map[string]dayclose.TransferResult{first: {Failed: true}}
	err := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, retry) }, time.Hour)
	}).GetWorkflowError()
	if err != nil {
		t.Fatal(err)
	}
	requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice", "EnsureLiquidity",
		"SendSettlement", "WaitTransfer", "BlockTransferFailed", "SendSettlement", "WaitTransfer", "PostSettlement", "ConfirmSettled", "RunRecon")
	want := dayclose.SendInput{Key: retry, BusinessDate: date, To: address, NetMinor: netPaid}
	if len(s.sends) != 2 || s.sends[1] != want {
		t.Fatalf("SendSettlement calls = %+v, want the first, then %+v: the same net to the same address", s.sends, want)
	}
	if !slices.Equal(s.waitKeys, []string{first, retry}) {
		t.Fatalf("WaitTransfer keys = %v, want %s then %s", s.waitKeys, first, retry)
	}
	post := dayclose.PostInput{Key: "stl:" + date, BusinessDate: date, NetMinor: netPaid, IntentKey: retry, TxHash: txHash}
	if len(s.posts) != 1 || s.posts[0] != post {
		t.Fatalf("PostSettlement calls = %+v, want one %+v", s.posts, post)
	}
}

func TestDailyClose_RetryKeysBufferedTogether_NewestWinsOlderIgnored(t *testing.T) {
	s := newStandIns()
	first, third := "settlement:"+date, "settlement:"+date+":3"
	s.waits = map[string]dayclose.TransferResult{first: {Failed: true}}
	err := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(dayclose.ResumeSignal, third)
			env.SignalWorkflow(dayclose.ResumeSignal, "settlement:"+date+":2") // older than :3, so ignored
		}, time.Hour)
	}).GetWorkflowError()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.sends) != 2 || s.sends[1].Key != third {
		t.Fatalf("SendSettlement calls = %+v, want the first, then %s only", s.sends, third)
	}
	if !slices.Equal(s.waitKeys, []string{first, third}) {
		t.Fatalf("WaitTransfer keys = %v, want %s then %s", s.waitKeys, first, third)
	}
}

func TestDailyClose_ResumeWithOtherDateOrOlderKey_Ignored(t *testing.T) {
	s := newStandIns()
	s.transferFailed = true
	env := start(t, s, func(env *testsuite.TestWorkflowEnvironment) {
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, "settlement:2026-12-04:2") }, time.Hour)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, "settlement:"+date) }, 2*time.Hour)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(dayclose.ResumeSignal, "settlement:"+date+":02") }, 3*time.Hour)
		env.RegisterDelayedCallback(func() {
			if n := countIn(s.calls, "WaitTransfer"); n != 4 {
				t.Errorf("%d WaitTransfer calls, want 4: each resume re-checks the same transfer", n)
			}
			env.CancelWorkflow()
		}, 4*time.Hour)
	})
	var canceled *temporal.CanceledError
	if err := env.GetWorkflowError(); !errors.As(err, &canceled) {
		t.Fatalf("workflow error = %v, want still waiting on the failed transfer", err)
	}
	if len(s.sends) != 1 {
		t.Fatalf("SendSettlement calls = %+v, want only the first: no signal named a later intent of this date", s.sends)
	}
}

func TestDailyClose_CancelledTransfer_BlocksTransferCancelled(t *testing.T) {
	s := newStandIns()
	s.transferCancelled = true
	waitsForResume(t, s, func() {
		requireCalls(t, s.calls, "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "CheckAdvice",
			"EnsureLiquidity", "SendSettlement", "WaitTransfer", "BlockTransferCancelled")
	})
	if len(s.posts) != 0 {
		t.Fatalf("PostSettlement calls = %+v, want none: a cancelled transfer paid nothing", s.posts)
	}
}

func TestWorkflowID_IsDailyCloseAndTheDate(t *testing.T) {
	if got := dayclose.WorkflowID(date); got != "daily-close-2026-12-05" {
		t.Fatalf("WorkflowID = %q", got)
	}
}

func countIn(calls []string, name string) int {
	n := 0
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}
