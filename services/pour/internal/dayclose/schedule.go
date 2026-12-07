package dayclose

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// ScheduleID is the Temporal schedule that runs ScheduledClose.
const ScheduleID = "daily-close"

// scheduledStartTime is the search attribute Temporal sets on a run a schedule starts: the action's nominal time.
var scheduledStartTime = temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime")

// EnsureSchedule creates the daily-close schedule with cronSpec, or updates the spec of the one that exists. An empty
// spec makes no call at all: the schedule is off unless configured. Turning the setting off later leaves an existing
// schedule in place.
func EnsureSchedule(ctx context.Context, sc client.ScheduleClient, cronSpec string) error {
	if cronSpec == "" {
		return nil
	}
	spec := client.ScheduleSpec{CronExpressions: []string{cronSpec}}
	_, err := sc.Create(ctx, client.ScheduleOptions{
		ID: ScheduleID, Spec: spec,
		Action: &client.ScheduleWorkflowAction{ID: "scheduled-close", Workflow: ScheduledClose, TaskQueue: TaskQueue},
	})
	if !errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
		return err
	}
	return sc.GetHandle(ctx, ScheduleID).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			s := in.Description.Schedule
			s.Spec = &spec
			return &client.ScheduleUpdate{Schedule: &s}, nil
		},
	})
}

// ScheduledClose is the schedule's action: it cuts the open day at network-sim, keyed by the schedule's nominal time
// so a retry cuts once, then starts DailyClose for the date that came back. It waits only for the close to start,
// because a blocked day can wait for days; the close outlives it. A close already started (an operator's CloseDay got
// there first) is success.
func ScheduledClose(ctx workflow.Context) error {
	nominal, ok := workflow.GetTypedSearchAttributes(ctx).GetTime(scheduledStartTime)
	if !ok {
		return temporal.NewNonRetryableApplicationError("ScheduledClose runs only from the daily-close schedule", "not_scheduled", nil)
	}
	ctx = workflow.WithActivityOptions(ctx, closeActivityOptions)
	var a *Activities
	var businessDate string
	if err := workflow.ExecuteActivity(ctx, a.CutDay, "close-day:"+nominal.UTC().Format(time.RFC3339)).Get(ctx, &businessDate); err != nil {
		return err
	}
	child := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID: WorkflowID(businessDate), TaskQueue: TaskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
		ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})
	err := workflow.ExecuteChildWorkflow(child, DailyClose, businessDate).GetChildWorkflowExecution().Get(ctx, nil)
	if temporal.IsWorkflowExecutionAlreadyStartedError(err) {
		return nil
	}
	return err
}

// CutDay asks network-sim to cut the open business date (POST /v1/days/close) under idempotencyKey and returns the
// date. Any answer but 200 is retryable; the error names the status, never the body.
func (a *Activities) CutDay(ctx context.Context, idempotencyKey string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.NetworkSimURL+"/v1/days/close", strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	var cut struct {
		BusinessDate string `json:"business_date"`
	}
	if err := a.doJSON(req, &cut); err != nil {
		return "", err
	}
	if cut.BusinessDate == "" {
		return "", fmt.Errorf("POST /v1/days/close: the reply has no business date")
	}
	return cut.BusinessDate, nil
}
