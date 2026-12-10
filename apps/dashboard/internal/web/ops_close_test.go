package web_test

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// CloseNow answers the open day as pour does: the same nominal time always closes the same date.
func (p *fakePour) CloseNow(_ context.Context, in *pourv1.CloseNowRequest, _ ...grpc.CallOption) (*pourv1.CloseNowResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	p.closeNominals = append(p.closeNominals, in.GetNominalTime().AsTime())
	return &pourv1.CloseNowResponse{BusinessDate: opsDay, WorkflowId: "daily-close-" + opsDay}, nil
}

func (p *fakePour) GetCloseSchedule(context.Context, *pourv1.GetCloseScheduleRequest, ...grpc.CallOption) (*pourv1.GetCloseScheduleResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.schedule == nil {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	return p.schedule, nil
}

func (p *fakePour) closeCalls() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Time(nil), p.closeNominals...)
}

// closeForm is the Close the day now form as the days page drew it at testNow.
func closeForm(confirm bool) url.Values {
	f := url.Values{"at": {testNow.Format(time.RFC3339)}}
	if confirm {
		f.Set("confirm", "yes")
	}
	return f
}

func (g *opsRig) closeNow() (string, error) {
	rec := g.do("POST", "/ops/days/close", closeForm(true))
	m := outcome.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return html.UnescapeString(m[1]), nil
}

// The days page offers the button with the nominal time minted when it was drawn.
func TestOps_Days_OfferCloseNowWithTheNominalTime(t *testing.T) {
	g := newOpsRig(t, "", "")
	body := g.do("GET", "/ops/days", nil).Body.String()
	mustContain(t, body, `action="/ops/days/close"`, `name="at" value="`+testNow.Format(time.RFC3339)+`"`, `id="close-now"`)
}

func TestOps_CloseNow_ConfirmStepCallsNothing(t *testing.T) {
	g := newOpsRig(t, "", "")
	rec := g.do("POST", "/ops/days/close", closeForm(false))
	mustContain(t, rec.Body.String(), `name="confirm" value="yes"`, `action="/ops/days/close"`, `value="`+testNow.Format(time.RFC3339)+`"`, "Cancel")
	if n := len(g.pour.closeCalls()); n != 0 {
		t.Fatalf("%d CloseNow calls before the confirm, want none", n)
	}
}

func TestOps_CloseNow_SendsTheNominalTimeAndSaysWhatClosed(t *testing.T) {
	g := newOpsRig(t, "", "")
	got, err := g.closeNow()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, opsDay) || !strings.Contains(got, "daily-close-"+opsDay) {
		t.Fatalf("outcome %q, want the date and its workflow ID", got)
	}
	if calls := g.pour.closeCalls(); len(calls) != 1 || !calls[0].Equal(testNow) {
		t.Fatalf("CloseNow calls %v, want one at %s", calls, testNow)
	}
}

func TestOps_CloseNow_Duplicate(t *testing.T) {
	g := newOpsRig(t, "", "")
	idempotencytest.Duplicate(t, g.closeNow)
	if n := len(g.pour.closeCalls()); n != 1 {
		t.Fatalf("%d CloseNow calls for a double click, want 1", n)
	}
}

func TestOps_CloseNow_Concurrent(t *testing.T) {
	g := newOpsRig(t, "", "")
	idempotencytest.Concurrent(t, 20, g.closeNow)
	if n := len(g.pour.closeCalls()); n != 1 {
		t.Fatalf("%d CloseNow calls for 20 clicks at once, want 1", n)
	}
}

func TestOps_CloseNow_BadNominalTime_SendsNothing(t *testing.T) {
	g := newOpsRig(t, "", "")
	for _, at := range []string{"", "yesterday", "1733500000"} {
		rec := g.do("POST", "/ops/days/close", url.Values{"at": {at}, "confirm": {"yes"}})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("close with at=%q: %d, want 400", at, rec.Code)
		}
	}
	if n := len(g.pour.closeCalls()); n != 0 {
		t.Fatalf("%d CloseNow calls for bad forms, want none", n)
	}
}

func TestOps_CloseNow_PourDown_ShowsANoticeAndCanBeSentAgain(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.down = true
	mustContain(t, g.do("POST", "/ops/days/close", closeForm(true)).Body.String(), "pour is not reachable")
	g.pour.down = false
	if _, err := g.closeNow(); err != nil {
		t.Fatalf("the same click after pour is back: %v", err)
	}
}

func TestOps_CloseNow_NeedsTheOpsAuth(t *testing.T) {
	g := newOpsRig(t, opsAuth, "")
	anonymous := *g
	anonymous.auth = ""
	if rec := anonymous.do("POST", "/ops/days/close", closeForm(true)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("close without credentials: %d, want 401", rec.Code)
	}
	if n := len(g.pour.closeCalls()); n != 0 {
		t.Fatalf("%d CloseNow calls without credentials, want none", n)
	}
}

func TestOps_Days_SayWhetherTheCloseIsScheduled(t *testing.T) {
	next := time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		schedule *pourv1.GetCloseScheduleResponse
		want     string
	}{
		{"none", &pourv1.GetCloseScheduleResponse{}, "No daily close is scheduled"},
		{"on", &pourv1.GetCloseScheduleResponse{Scheduled: true, NextCloseTime: timestamppb.New(next)}, "next at 2026-12-07 05:00 UTC"},
		{"paused", &pourv1.GetCloseScheduleResponse{Scheduled: true, Paused: true}, "scheduled but paused"},
		{"unknown", nil, "Pour did not say whether a daily close is scheduled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newOpsRig(t, "", "")
			g.pour.schedule = tc.schedule
			body := g.do("GET", "/ops/days", nil).Body.String()
			mustContain(t, body, `id="close-schedule"`, tc.want)
		})
	}
}
