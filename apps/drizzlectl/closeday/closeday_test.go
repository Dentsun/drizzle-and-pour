package closeday

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
)

// fakePour answers CloseDay with the first status and GetBatch with the next ones, one per call.
type fakePour struct {
	closed   []string
	statuses []string
	polls    atomic.Int32
	closeErr error
}

func (f *fakePour) CloseDay(_ context.Context, in *pourv1.CloseDayRequest, _ ...grpc.CallOption) (*pourv1.CloseDayResponse, error) {
	f.closed = append(f.closed, in.GetBusinessDate())
	if f.closeErr != nil {
		return nil, f.closeErr
	}
	return &pourv1.CloseDayResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "running"}}, nil
}

func (f *fakePour) GetBatch(_ context.Context, in *pourv1.GetBatchRequest, _ ...grpc.CallOption) (*pourv1.GetBatchResponse, error) {
	i := int(f.polls.Add(1)) - 1
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	return &pourv1.GetBatchResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: f.statuses[i], NetMinor: 527}}, nil
}

func TestCutDay_PostsTheKeyAndReadsTheDate(t *testing.T) {
	var gotKey, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		raw, _ := json.Marshal(b)
		gotKey, gotBody = r.Header.Get("Idempotency-Key"), string(raw)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/days/close" {
			t.Errorf("%s %s, want POST /v1/days/close", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"business_date":"2026-12-06","record_count":3,"net_minor":527}`))
	}))
	defer srv.Close()

	cut, err := CutDay(context.Background(), srv.Client(), srv.URL+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	if cut != (Cut{BusinessDate: "2026-12-06", RecordCount: 3, NetMinor: 527}) {
		t.Errorf("cut %+v", cut)
	}
	if gotKey == "" || gotBody != "{}" {
		t.Errorf("key %q body %s, want a key and an empty body", gotKey, gotBody)
	}
}

func TestCutDay_NamesTheDateWhenGiven(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		raw, _ := json.Marshal(b)
		gotBody = string(raw)
		_, _ = w.Write([]byte(`{"business_date":"2026-12-06","record_count":0,"net_minor":0}`))
	}))
	defer srv.Close()
	if _, err := CutDay(context.Background(), srv.Client(), srv.URL, "2026-12-06"); err != nil {
		t.Fatal(err)
	}
	if gotBody != `{"business_date":"2026-12-06"}` {
		t.Errorf("body %s", gotBody)
	}
}

func TestCutDay_RefusalShowsTheCodeNotTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"date_not_open","message":"2026-12-09 is not open"}`))
	}))
	defer srv.Close()
	_, err := CutDay(context.Background(), srv.Client(), srv.URL, "2026-12-09")
	if err == nil || !strings.Contains(err.Error(), "date_not_open") || !strings.Contains(err.Error(), "409") {
		t.Errorf("error %v, want the code and the status", err)
	}
}

func TestSettle_WaitsForComputed(t *testing.T) {
	p := &fakePour{statuses: []string{"running", "running", "computed"}}
	b, err := Settle(context.Background(), p, "2026-12-06", time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	if b.GetStatus() != "computed" || b.GetNetMinor() != 527 || p.polls.Load() != 3 {
		t.Errorf("batch %v after %d polls, want computed after 3", b, p.polls.Load())
	}
	if len(p.closed) != 1 || p.closed[0] != "2026-12-06" {
		t.Errorf("closed %v, want the date once", p.closed)
	}
}

func TestSettle_BlockedIsAnAnswerNotAnError(t *testing.T) {
	p := &fakePour{statuses: []string{"blocked"}}
	b, err := Settle(context.Background(), p, "2026-12-06", time.Nanosecond)
	if err != nil || b.GetStatus() != "blocked" {
		t.Errorf("batch %v err %v, want blocked and no error", b, err)
	}
}

func TestSettle_GivesUpWhenTheContextEnds(t *testing.T) {
	p := &fakePour{statuses: []string{"running"}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := Settle(ctx, p, "2026-12-06", time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v, want the context's deadline", err)
	}
}

func TestSettle_CloseDayFailureIsReturned(t *testing.T) {
	p := &fakePour{statuses: []string{"computed"}, closeErr: status.Error(codes.Unavailable, "temporal is down")}
	if _, err := Settle(context.Background(), p, "2026-12-06", time.Nanosecond); status.Code(err) != codes.Unavailable {
		t.Errorf("error %v, want Unavailable", err)
	}
}
