package dayclose_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
)

const date = "2026-12-05"

// stand-ins replace the real activities under their registered names and record each call in order.
type standIns struct {
	calls       []string
	fetchFails  int
	validate    error
	validated   dayclose.FileRef
	postFails   int
	posted      dayclose.FileRef
	expiredFor  string
	expireFails int
	netFor      dayclose.FileRef
	netFails    int
}

func (s *standIns) register(env *testsuite.TestWorkflowEnvironment) {
	env.RegisterActivityWithOptions(func(_ context.Context, d string) (dayclose.FileRef, error) {
		s.calls = append(s.calls, "FetchFile")
		if s.fetchFails > 0 {
			s.fetchFails--
			return dayclose.FileRef{}, errors.New("network-sim answered 404")
		}
		return dayclose.FileRef{FileID: "file-1", BusinessDate: d, SHA256: "abc"}, nil
	}, activity.RegisterOptions{Name: "FetchFile"})
	env.RegisterActivityWithOptions(func(_ context.Context, ref dayclose.FileRef) error {
		s.calls = append(s.calls, "ValidateFile")
		s.validated = ref
		return s.validate
	}, activity.RegisterOptions{Name: "ValidateFile"})
	env.RegisterActivityWithOptions(func(_ context.Context, ref dayclose.FileRef) error {
		s.calls = append(s.calls, "PostRecords")
		s.posted = ref
		if s.postFails > 0 {
			s.postFails--
			return errors.New("ledger unavailable")
		}
		return nil
	}, activity.RegisterOptions{Name: "PostRecords"})
	env.RegisterActivityWithOptions(func(_ context.Context, d string) error {
		s.calls = append(s.calls, "ExpireHolds")
		s.expiredFor = d
		if s.expireFails > 0 {
			s.expireFails--
			return errors.New("ledger unavailable")
		}
		return nil
	}, activity.RegisterOptions{Name: "ExpireHolds"})
	env.RegisterActivityWithOptions(func(_ context.Context, ref dayclose.FileRef) error {
		s.calls = append(s.calls, "ComputeNet")
		s.netFor = ref
		if s.netFails > 0 {
			s.netFails--
			return errors.New("database unavailable")
		}
		return nil
	}, activity.RegisterOptions{Name: "ComputeNet"})
}

func run(t *testing.T, s *standIns) error {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	s.register(env)
	env.ExecuteWorkflow(dayclose.DailyClose, date)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	return env.GetWorkflowError()
}

func TestDailyClose_BadTotal_RejectsAndPostsNothing(t *testing.T) {
	s := &standIns{validate: temporal.NewNonRetryableApplicationError("clearing file file-1 rejected: totals", "bad_file", nil)}
	err := run(t, s)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != "bad_file" {
		t.Fatalf("workflow error = %v, want an application error of type bad_file", err)
	}
	if want := []string{"FetchFile", "ValidateFile"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v and nothing after the rejection", s.calls, want)
	}
}

func TestDailyClose_GoodFile_FetchesValidatesThenPosts(t *testing.T) {
	s := &standIns{}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v", s.calls, want)
	}
	want := dayclose.FileRef{FileID: "file-1", BusinessDate: date, SHA256: "abc"}
	if s.validated != want {
		t.Fatalf("ValidateFile got %+v, want the FileRef FetchFile returned, %+v", s.validated, want)
	}
	if s.posted != want {
		t.Fatalf("PostRecords got %+v, want the FileRef FetchFile returned, %+v", s.posted, want)
	}
}

func TestDailyClose_GoodFile_ExpiresHoldsForTheDateThenComputesTheNet(t *testing.T) {
	s := &standIns{}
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
	s := &standIns{expireFails: 1}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ExpireHolds", "ComputeNet"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v", s.calls, want)
	}
}

func TestDailyClose_NetFails_RetriedUntilItSucceeds(t *testing.T) {
	s := &standIns{netFails: 1}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet", "ComputeNet"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v", s.calls, want)
	}
}

func TestDailyClose_PostingFails_RetriedUntilItSucceeds(t *testing.T) {
	s := &standIns{postFails: 1}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"FetchFile", "ValidateFile", "PostRecords", "PostRecords", "ExpireHolds", "ComputeNet"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v", s.calls, want)
	}
}

func TestDailyClose_FileNotCutYet_RetriesUntilItExists(t *testing.T) {
	s := &standIns{fetchFails: 2}
	if err := run(t, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"FetchFile", "FetchFile", "FetchFile", "ValidateFile", "PostRecords", "ExpireHolds", "ComputeNet"}; !slices.Equal(s.calls, want) {
		t.Fatalf("activities = %v, want %v", s.calls, want)
	}
}

func TestWorkflowID_IsDailyCloseAndTheDate(t *testing.T) {
	if got := dayclose.WorkflowID(date); got != "daily-close-2026-12-05" {
		t.Fatalf("WorkflowID = %q", got)
	}
}
