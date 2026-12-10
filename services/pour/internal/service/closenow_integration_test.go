//go:build integration

package service_test

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
)

// closeNowEnv is newEnv with network-sim cutting the env's date, and a nominal time random in 2200-2299 because
// Temporal keeps the close-now workflow ID, which the time fixes, across test runs.
func closeNowEnv(t *testing.T) (*env, time.Time) {
	t.Helper()
	e := newEnv(t)
	e.sim.CutAs(e.date)
	nominal := time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(rand.Int64N(100*365*24*3600)) * time.Second) //nolint:gosec // G404: spreads test times, not a secret
	t.Cleanup(func() {
		_ = e.tc.TerminateWorkflow(context.Background(), dayclose.CloseNowWorkflowID(nominal), "", "test ended")
	})
	return e, nominal
}

func (e *env) closeNowOnce(t *testing.T, nominal time.Time) func() (string, error) {
	t.Helper()
	return func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		r, err := e.svc.CloseNow(ctx, &pourv1.CloseNowRequest{NominalTime: timestamppb.New(nominal)})
		return r.GetBusinessDate() + " " + r.GetWorkflowId(), err
	}
}

// requireOneCloseNow checks that the calls answered the env's date and its close, network-sim was asked to cut under
// one key exactly once, and the date has one DailyClose run.
func (e *env) requireOneCloseNow(t *testing.T, got string, nominal time.Time, runID string) {
	t.Helper()
	if want := e.date + " " + dayclose.WorkflowID(e.date); got != want {
		t.Fatalf("CloseNow = %q, want %q", got, want)
	}
	cuts := e.sim.Cuts()
	if len(cuts) != 1 || cuts["close-day:"+nominal.Format(time.RFC3339)] != 1 {
		t.Fatalf("network-sim cuts by key %v, want one under close-day:%s", cuts, nominal.Format(time.RFC3339))
	}
	if id := e.runID(t); runID != "" && id != runID {
		t.Fatalf("DailyClose run %s, want the first run %s", id, runID)
	}
}

func TestCloseNow_Duplicate(t *testing.T) {
	e, nominal := closeNowEnv(t)
	call := e.closeNowOnce(t, nominal)
	idempotencytest.Duplicate(t, call)
	got, _ := call()
	e.requireOneCloseNow(t, got, nominal, "")
}

func TestCloseNow_Concurrent(t *testing.T) {
	e, nominal := closeNowEnv(t)
	call := e.closeNowOnce(t, nominal)
	idempotencytest.Concurrent(t, 20, call)
	got, _ := call()
	e.requireOneCloseNow(t, got, nominal, "")
}

// An operator's CloseDay started the date's close first: CloseNow counts it as done and starts no second run.
func TestCloseNow_AfterCloseDay_ReturnsTheSameClose(t *testing.T) {
	e, nominal := closeNowEnv(t)
	e.close(t)
	first := e.runID(t)
	got, err := e.closeNowOnce(t, nominal)()
	if err != nil {
		t.Fatal(err)
	}
	e.requireOneCloseNow(t, got, nominal, first)
}
