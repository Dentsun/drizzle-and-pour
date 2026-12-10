package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth/opsauthtest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/service"
)

// The date is checked before Temporal or the database is touched, so neither is needed here.
func TestCloseDay_BadDate_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	for _, d := range []string{"", "2026-1-05", "2026-02-30", "05/12/2026", "2026-12-05T00:00:00Z"} {
		_, err := s.CloseDay(t.Context(), &pourv1.CloseDayRequest{BusinessDate: d})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CloseDay(%q): %v, want InvalidArgument", d, err)
		}
	}
}

func TestResumeDay_BadDate_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	for _, d := range []string{"", "2026-1-05", "2026-02-30"} {
		_, err := s.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: d})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ResumeDay(%q): %v, want InvalidArgument", d, err)
		}
	}
}

// The request is checked before the database, Temporal or treasury is touched, so none is needed here.
func TestRetrySettlement_BadKey_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	const d = "2026-12-05"
	for _, tc := range []struct{ note, key string }{
		{"paid again", "settlement:" + d + ":2"},
		{"paid again", "retry:2026-12-04:2"},
		{"paid again", "retry:" + d + ":1"},
		{"paid again", "retry:" + d + ":0"},
		{"paid again", "retry:" + d + ":02"},
		{"paid again", "retry:" + d + ":+2"},
		{"paid again", "retry:" + d},
		{"paid again", ""},
		{"", "retry:" + d + ":2"},
		{"  ", "retry:" + d + ":2"},
	} {
		_, err := s.RetrySettlement(t.Context(), &pourv1.RetrySettlementRequest{BusinessDate: d, Note: tc.note, IdempotencyKey: tc.key})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("RetrySettlement(note %q, key %q): %v, want InvalidArgument", tc.note, tc.key, err)
		}
	}
}

func TestResolveUnverified_KeyNotFromNote_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	const d, note = "2026-12-05", "checked the explorer"
	sum := sha256.Sum256([]byte(note))
	good := "resolve-unverified:" + d + ":" + hex.EncodeToString(sum[:])
	empty := sha256.Sum256(nil)
	for _, tc := range []struct{ note, key string }{
		{note, "resolve-unverified:" + d + ":" + hex.EncodeToString(empty[:])},
		{note, "resolve-unverified:2026-12-04:" + hex.EncodeToString(sum[:])},
		{note, good + "0"},
		{note, ""},
		{"", "resolve-unverified:" + d + ":" + hex.EncodeToString(empty[:])},
		{"other note", good},
	} {
		_, err := s.ResolveUnverified(t.Context(), &pourv1.ResolveUnverifiedRequest{BusinessDate: d, Note: tc.note, IdempotencyKey: tc.key})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ResolveUnverified(note %q, key %q): %v, want InvalidArgument", tc.note, tc.key, err)
		}
	}
}

// The range is checked before the database is touched.
func TestListBatches_BadRange_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	for _, tc := range []struct{ from, to string }{
		{"", "2026-12-05"},
		{"2026-12-05", ""},
		{"2026-12-05", "2026-02-30"},
		{"2026-12-06", "2026-12-05"},
		{"2025-12-04", "2026-12-06"},
	} {
		_, err := s.ListBatches(t.Context(), &pourv1.ListBatchesRequest{From: tc.from, To: tc.to})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ListBatches(%q, %q): %v, want InvalidArgument", tc.from, tc.to, err)
		}
	}
}

// A date is required unless a lifecycle is named; the check comes before the database is touched.
func TestListClearingRecords_NoDateWithoutLifecycle_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	for _, tc := range []struct{ date, lifecycle string }{{"", ""}, {"2026-02-30", ""}, {"2026-02-30", "lc-a"}, {"05/12/2026", "lc-a"}} {
		_, err := s.ListClearingRecords(t.Context(), &pourv1.ListClearingRecordsRequest{BusinessDate: tc.date, LifecycleId: tc.lifecycle})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ListClearingRecords(%q, %q): %v, want InvalidArgument", tc.date, tc.lifecycle, err)
		}
	}
}

// The new read sits behind the ops authentication: without the credentials the handler is never reached, with them it
// answers (a request it refuses before the database, so none is needed here).
func TestOpsReads_RefuseWithoutCredentials(t *testing.T) {
	anonymous, operator := opsauthtest.Serve(t, func(s *grpc.Server) {
		pourv1.RegisterPourServiceServer(s, service.New(nil, nil, "unused", clock.System(), nil))
	})
	req := &pourv1.ListClearingRecordsRequest{LifecycleId: "lc-a", BusinessDate: "2026-02-30"}
	if _, err := pourv1.NewPourServiceClient(anonymous).ListClearingRecords(t.Context(), req); status.Code(err) != codes.Unauthenticated {
		t.Errorf("ListClearingRecords without credentials: %v, want Unauthenticated", err)
	}
	if _, err := pourv1.NewPourServiceClient(operator).ListClearingRecords(t.Context(), req); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ListClearingRecords with credentials: %v, want InvalidArgument from the handler", err)
	}
}

// fakeTemporal answers the calls CloseNow and GetCloseSchedule make; every other method panics (the nil interface).
type fakeTemporal struct {
	client.Client
	client.ScheduleHandle
	started   []client.StartWorkflowOptions
	args      []any
	startErr  error
	date      string
	schedule  *client.ScheduleDescription
	describeE error
}

func (f *fakeTemporal) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ any, args ...any) (client.WorkflowRun, error) {
	f.started, f.args = append(f.started, o), append(f.args, args...)
	if f.startErr != nil {
		return nil, f.startErr
	}
	return fakeRun{date: f.date}, nil
}

func (f *fakeTemporal) ScheduleClient() client.ScheduleClient { return fakeSchedules{f: f} }

// fakeSchedules hands out the fake's one schedule handle.
type fakeSchedules struct {
	client.ScheduleClient
	f *fakeTemporal
}

func (s fakeSchedules) GetHandle(_ context.Context, id string) client.ScheduleHandle {
	if id != "daily-close" {
		panic("unexpected schedule " + id)
	}
	return s.f
}

func (f *fakeTemporal) Describe(context.Context) (*client.ScheduleDescription, error) {
	return f.schedule, f.describeE
}

// fakeRun is a started CloseNow run; an empty date makes Get wait until the context ends, as a close not started yet.
type fakeRun struct {
	client.WorkflowRun
	date string
}

func (r fakeRun) Get(ctx context.Context, out any) error {
	if r.date == "" {
		<-ctx.Done()
		return ctx.Err()
	}
	*out.(*string) = r.date
	return nil
}

var closeNominal = time.Date(2026, 12, 6, 0, 5, 0, 987_000_000, time.UTC)

func TestCloseNow_StartsTheRunKeyedByTheNominalTime(t *testing.T) {
	tc := &fakeTemporal{date: "2026-12-05"}
	s := service.New(nil, tc, "pour-q", clock.System(), nil)
	res, err := s.CloseNow(t.Context(), &pourv1.CloseNowRequest{NominalTime: timestamppb.New(closeNominal)})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetBusinessDate() != "2026-12-05" || res.GetWorkflowId() != "daily-close-2026-12-05" {
		t.Fatalf("CloseNow = %v, want 2026-12-05 as daily-close-2026-12-05", res)
	}
	o := tc.started[0]
	if o.ID != "close-now-2026-12-06T00:05:00Z" || o.TaskQueue != "pour-q" ||
		o.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY || o.WorkflowExecutionErrorWhenAlreadyStarted {
		t.Fatalf("started %+v, want close-now-<nominal> on pour-q, rerun only after a failure, joining a started run", o)
	}
	if got, ok := tc.args[0].(time.Time); !ok || !got.Equal(closeNominal.Truncate(time.Second)) {
		t.Fatalf("CloseNow workflow given %v, want the nominal time at whole seconds", tc.args[0])
	}
}

// Without a nominal time every caller would share one key; the check comes before Temporal is touched.
func TestCloseNow_NoNominalTime_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System(), nil)
	for _, ts := range []*timestamppb.Timestamp{nil, {}, {Seconds: 1, Nanos: -1}} {
		if _, err := s.CloseNow(t.Context(), &pourv1.CloseNowRequest{NominalTime: ts}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("CloseNow(%v): %v, want InvalidArgument", ts, err)
		}
	}
}

func TestCloseNow_TemporalDownOrSlow_Unavailable(t *testing.T) {
	req := &pourv1.CloseNowRequest{NominalTime: timestamppb.New(closeNominal)}
	down := service.New(nil, &fakeTemporal{startErr: errors.New("connection refused")}, "q", clock.System(), nil)
	if _, err := down.CloseNow(t.Context(), req); status.Code(err) != codes.Unavailable {
		t.Errorf("CloseNow with Temporal down: %v, want Unavailable", err)
	}
	slow := service.New(nil, &fakeTemporal{}, "q", clock.System(), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := slow.CloseNow(ctx, req); status.Code(err) != codes.Unavailable {
		t.Errorf("CloseNow whose close has not started by the deadline: %v, want Unavailable", err)
	}
}

func TestGetCloseSchedule_ReportsTheSchedule(t *testing.T) {
	next := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		fake *fakeTemporal
		want *pourv1.GetCloseScheduleResponse
		code codes.Code
	}{
		{"none", &fakeTemporal{describeE: serviceerror.NewNotFound("schedule not found")}, &pourv1.GetCloseScheduleResponse{}, codes.OK},
		{"on", &fakeTemporal{schedule: &client.ScheduleDescription{Schedule: client.Schedule{State: &client.ScheduleState{}},
			Info: client.ScheduleInfo{NextActionTimes: []time.Time{next, next.AddDate(0, 0, 1)}}}},
			&pourv1.GetCloseScheduleResponse{Scheduled: true, NextCloseTime: timestamppb.New(next)}, codes.OK},
		{"paused", &fakeTemporal{schedule: &client.ScheduleDescription{Schedule: client.Schedule{State: &client.ScheduleState{Paused: true}}}},
			&pourv1.GetCloseScheduleResponse{Scheduled: true, Paused: true}, codes.OK},
		{"temporal down", &fakeTemporal{describeE: serviceerror.NewUnavailable("connection refused")}, nil, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := service.New(nil, tc.fake, "q", clock.System(), nil).GetCloseSchedule(t.Context(), &pourv1.GetCloseScheduleRequest{})
			if status.Code(err) != tc.code || (tc.want != nil && !proto.Equal(got, tc.want)) {
				t.Fatalf("GetCloseSchedule = %v, %v; want %v, %v", got, err, tc.want, tc.code)
			}
		})
	}
}

// The new RPCs sit behind the ops authentication like the others.
func TestCloseNowAndSchedule_RefuseWithoutCredentials(t *testing.T) {
	anonymous, operator := opsauthtest.Serve(t, func(s *grpc.Server) {
		pourv1.RegisterPourServiceServer(s, service.New(nil, &fakeTemporal{describeE: serviceerror.NewNotFound("none")}, "q", clock.System(), nil))
	})
	ctx := t.Context()
	if _, err := pourv1.NewPourServiceClient(anonymous).CloseNow(ctx, &pourv1.CloseNowRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("CloseNow without credentials: %v, want Unauthenticated", err)
	}
	if _, err := pourv1.NewPourServiceClient(anonymous).GetCloseSchedule(ctx, &pourv1.GetCloseScheduleRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("GetCloseSchedule without credentials: %v, want Unauthenticated", err)
	}
	if _, err := pourv1.NewPourServiceClient(operator).CloseNow(ctx, &pourv1.CloseNowRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CloseNow with credentials: %v, want InvalidArgument from the handler", err)
	}
	if _, err := pourv1.NewPourServiceClient(operator).GetCloseSchedule(ctx, &pourv1.GetCloseScheduleRequest{}); err != nil {
		t.Errorf("GetCloseSchedule with credentials: %v", err)
	}
}
