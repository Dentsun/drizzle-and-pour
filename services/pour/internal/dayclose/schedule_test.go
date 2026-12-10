package dayclose_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
)

// panickingSchedules is a ScheduleClient whose every method panics: the nil interface it embeds is called.
type panickingSchedules struct{ client.ScheduleClient }

func TestSchedule_OffByDefault(t *testing.T) {
	if err := dayclose.EnsureSchedule(t.Context(), panickingSchedules{}, ""); err != nil {
		t.Fatal(err)
	}
}

// existingSchedule answers Create as Temporal does when the schedule is there, and records the update.
type existingSchedule struct {
	client.ScheduleClient
	client.ScheduleHandle
	created client.ScheduleOptions
	updated *client.ScheduleUpdate
}

func (s *existingSchedule) Create(_ context.Context, o client.ScheduleOptions) (client.ScheduleHandle, error) {
	s.created = o
	return nil, temporal.ErrScheduleAlreadyRunning
}

func (s *existingSchedule) GetHandle(_ context.Context, id string) client.ScheduleHandle {
	if id != "daily-close" {
		panic("unexpected schedule " + id)
	}
	return s
}

func (s *existingSchedule) Update(_ context.Context, o client.ScheduleUpdateOptions) error {
	u, err := o.DoUpdate(client.ScheduleUpdateInput{Description: client.ScheduleDescription{Schedule: client.Schedule{
		Action: &client.ScheduleWorkflowAction{Workflow: "ScheduledClose", TaskQueue: dayclose.TaskQueue},
		Spec:   &client.ScheduleSpec{CronExpressions: []string{"0 1 * * *"}},
	}}})
	s.updated = u
	return err
}

func TestEnsureSchedule_Exists_UpdatesTheSpec(t *testing.T) {
	s := &existingSchedule{}
	if err := dayclose.EnsureSchedule(t.Context(), s, "5 0 * * *"); err != nil {
		t.Fatal(err)
	}
	if s.created.ID != "daily-close" || s.created.Spec.CronExpressions[0] != "5 0 * * *" {
		t.Fatalf("created %+v, want daily-close on 5 0 * * *", s.created)
	}
	if a, ok := s.created.Action.(*client.ScheduleWorkflowAction); !ok || a.TaskQueue != dayclose.TaskQueue {
		t.Fatalf("action %+v, want ScheduledClose on %s", s.created.Action, dayclose.TaskQueue)
	}
	if s.updated == nil || s.updated.Schedule.Spec.CronExpressions[0] != "5 0 * * *" || s.updated.Schedule.Action == nil {
		t.Fatalf("update %+v, want the new spec and the action kept", s.updated)
	}
}

func TestScheduledClose_CutsThenCloses(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var cutKey, closed, childID string
	env.RegisterActivityWithOptions(func(_ context.Context, key string) (string, error) {
		cutKey = key
		return date, nil
	}, activity.RegisterOptions{Name: "CutDay"})
	env.RegisterWorkflowWithOptions(func(ctx workflow.Context, d string) error {
		closed, childID = d, workflow.GetInfo(ctx).WorkflowExecution.ID
		return nil
	}, workflow.RegisterOptions{Name: "DailyClose"})
	nominal := time.Date(2026, 12, 6, 0, 5, 0, 0, time.UTC)
	if err := env.SetTypedSearchAttributesOnStart(temporal.NewSearchAttributes(
		temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime").ValueSet(nominal))); err != nil {
		t.Fatal(err)
	}
	env.ExecuteWorkflow(dayclose.ScheduledClose)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if cutKey != "close-day:2026-12-06T00:05:00Z" {
		t.Fatalf("CutDay key %q, want the nominal time's", cutKey)
	}
	if closed != date || childID != dayclose.WorkflowID(date) {
		t.Fatalf("child DailyClose(%q) as %q, want DailyClose(%q) as %q", closed, childID, date, dayclose.WorkflowID(date))
	}
}

// closeNowRig is a test environment with CutDay answering date for any key and DailyClose recorded, so several
// CloseNow runs can share one environment, as they share one Temporal namespace.
type closeNowRig struct {
	env      *testsuite.TestWorkflowEnvironment
	cutKeys  []string
	closes   []string // child workflow ID of each DailyClose run
	queues   []string // task queue of each DailyClose run
	closeFor time.Duration
}

func newCloseNowRig() *closeNowRig {
	var suite testsuite.WorkflowTestSuite
	r := &closeNowRig{env: suite.NewTestWorkflowEnvironment()}
	r.env.RegisterActivityWithOptions(func(_ context.Context, key string) (string, error) {
		r.cutKeys = append(r.cutKeys, key)
		return date, nil
	}, activity.RegisterOptions{Name: "CutDay"})
	r.env.RegisterWorkflowWithOptions(func(ctx workflow.Context, d string) error {
		info := workflow.GetInfo(ctx)
		r.closes, r.queues = append(r.closes, info.WorkflowExecution.ID), append(r.queues, info.TaskQueueName)
		return workflow.Sleep(ctx, r.closeFor)
	}, workflow.RegisterOptions{Name: "DailyClose"})
	r.env.RegisterWorkflow(dayclose.CloseNow)
	return r
}

var nominal = time.Date(2026, 12, 6, 0, 5, 0, 0, time.UTC)

func TestCloseNow_CutsThenStartsDailyClose_ReturnsTheDate(t *testing.T) {
	r := newCloseNowRig()
	r.env.SetStartWorkflowOptions(client.StartWorkflowOptions{TaskQueue: "pour-test-queue"})
	r.env.ExecuteWorkflow(dayclose.CloseNow, nominal)
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	var got string
	if err := r.env.GetWorkflowResult(&got); err != nil || got != date {
		t.Fatalf("CloseNow = %q, %v; want %s", got, err, date)
	}
	if len(r.cutKeys) != 1 || r.cutKeys[0] != "close-day:2026-12-06T00:05:00Z" {
		t.Fatalf("CutDay keys %v, want one with the nominal time's", r.cutKeys)
	}
	if len(r.closes) != 1 || r.closes[0] != dayclose.WorkflowID(date) {
		t.Fatalf("DailyClose runs %v, want one as %s", r.closes, dayclose.WorkflowID(date))
	}
	// The close runs where its parent's worker polls, so a test worker on its own queue runs it too.
	if r.queues[0] != "pour-test-queue" {
		t.Fatalf("DailyClose on queue %q, want its parent's", r.queues[0])
	}
}

// childCloseNow runs CloseNow as a child, as a second RPC with the same nominal time reaches Temporal as another run.
func childCloseNow(ctx workflow.Context, id string) (string, error) {
	var d string
	err := workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: id}),
		dayclose.CloseNow, nominal).Get(ctx, &d)
	return d, err
}

// Two runs for one nominal time send network-sim the same key, so it cuts once, and start one DailyClose: the second
// finds it already started and still answers the date.
func TestCloseNow_Twice_OneCutKeyAndOneClose(t *testing.T) {
	r := newCloseNowRig()
	r.closeFor = time.Hour
	r.env.ExecuteWorkflow(func(ctx workflow.Context) ([]string, error) {
		first, err := childCloseNow(ctx, "close-now-a")
		if err != nil {
			return nil, err
		}
		second, err := childCloseNow(ctx, "close-now-b")
		return []string{first, second}, err
	})
	var got []string
	if err := r.env.GetWorkflowResult(&got); err != nil || len(got) != 2 || got[0] != date || got[1] != date {
		t.Fatalf("two CloseNow runs = %v, %v; want %s twice", got, err, date)
	}
	if len(r.cutKeys) != 2 || r.cutKeys[0] != r.cutKeys[1] {
		t.Fatalf("CutDay keys %v, want the same key both times", r.cutKeys)
	}
	if len(r.closes) != 1 {
		t.Fatalf("DailyClose runs %v, want one", r.closes)
	}
}

// An operator's CloseDay for the date got there first: CloseNow counts it as done and returns the date.
func TestCloseNow_CloseAlreadyStartedByAnOperator_CountsAsDone(t *testing.T) {
	r := newCloseNowRig()
	r.closeFor = time.Hour
	r.env.ExecuteWorkflow(func(ctx workflow.Context) (string, error) {
		operator := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: dayclose.WorkflowID(date)})
		if err := workflow.ExecuteChildWorkflow(operator, "DailyClose", date).GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return "", err
		}
		return childCloseNow(ctx, "close-now-a")
	})
	var got string
	if err := r.env.GetWorkflowResult(&got); err != nil || got != date {
		t.Fatalf("CloseNow after an operator's close = %q, %v; want %s", got, err, date)
	}
	if len(r.closes) != 1 {
		t.Fatalf("DailyClose runs %v, want only the operator's", r.closes)
	}
}

func TestCloseNow_ZeroNominalTime_Fails(t *testing.T) {
	r := newCloseNowRig()
	r.env.ExecuteWorkflow(dayclose.CloseNow, time.Time{})
	if !r.env.IsWorkflowCompleted() || r.env.GetWorkflowError() == nil || len(r.cutKeys) != 0 {
		t.Fatalf("CloseNow without a nominal time: err %v, cuts %v; want a failure and no cut", r.env.GetWorkflowError(), r.cutKeys)
	}
}

func TestCutDay_PostsWithTheKey_ReturnsTheDate(t *testing.T) {
	var gotKey, gotPath string
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("Idempotency-Key"), r.Method+" "+r.URL.Path
		if refuse {
			http.Error(w, `{"error":"secret detail"}`, http.StatusConflict)
			return
		}
		_, _ = w.Write([]byte(`{"business_date":"2026-12-05","record_count":3,"net_minor":1613}`))
	}))
	defer srv.Close()
	var suite testsuite.WorkflowTestSuite
	acts := suite.NewTestActivityEnvironment()
	acts.RegisterActivity(&dayclose.Activities{HTTP: srv.Client(), NetworkSimURL: srv.URL})

	v, err := acts.ExecuteActivity("CutDay", "close-day:2026-12-06T00:05:00Z")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := v.Get(&got); err != nil || got != date {
		t.Fatalf("CutDay = %q, %v; want %s", got, err, date)
	}
	if gotKey != "close-day:2026-12-06T00:05:00Z" || gotPath != "POST /v1/days/close" {
		t.Fatalf("request %s with key %q", gotPath, gotKey)
	}

	refuse = true
	if _, err := acts.ExecuteActivity("CutDay", "close-day:x"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("CutDay on a refusal: %v, want an error without the body", err)
	}
}

func TestScheduledClose_NotFromASchedule_Fails(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(dayclose.ScheduledClose)
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() == nil {
		t.Fatal("ScheduledClose without a nominal time did not fail")
	}
}
