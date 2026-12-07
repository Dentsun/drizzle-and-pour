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
