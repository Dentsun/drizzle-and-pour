package service_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/service"
)

// The date is checked before Temporal or the database is touched, so neither is needed here.
func TestCloseDay_BadDate_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System())
	for _, d := range []string{"", "2026-1-05", "2026-02-30", "05/12/2026", "2026-12-05T00:00:00Z"} {
		_, err := s.CloseDay(t.Context(), &pourv1.CloseDayRequest{BusinessDate: d})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CloseDay(%q): %v, want InvalidArgument", d, err)
		}
	}
}

func TestResumeDay_BadDate_InvalidArgument(t *testing.T) {
	s := service.New(nil, nil, "unused", clock.System())
	for _, d := range []string{"", "2026-1-05", "2026-02-30"} {
		_, err := s.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: d})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ResumeDay(%q): %v, want InvalidArgument", d, err)
		}
	}
}
