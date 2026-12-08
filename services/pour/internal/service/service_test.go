package service_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
