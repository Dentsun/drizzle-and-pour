package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
)

// The service validates first, so the commit-time trigger is a backstop; this proves its error is mapped.
func TestFailed_CommitTimeUnbalancedIsUNBALANCED(t *testing.T) {
	err := failed("post transaction", &pgconn.PgError{Code: pgCheckViolation, Message: "transaction 0190 is unbalanced"})
	if status.Code(err) != codes.InvalidArgument || ReasonOf(err) != commonv1.Reason_REASON_UNBALANCED {
		t.Fatalf("got %v (reason %s)", err, ReasonOf(err))
	}
}

func TestFailed_OtherCheckViolationIsInternal(t *testing.T) {
	err := failed("post transaction", &pgconn.PgError{Code: pgCheckViolation, Message: `new row violates check constraint "entries_amount_minor_check"`})
	if status.Code(err) != codes.Internal || ReasonOf(err) != commonv1.Reason_REASON_UNSPECIFIED {
		t.Fatalf("got %v (reason %s)", err, ReasonOf(err))
	}
}

func TestFailed_PassesStatusErrorsAndContextErrors(t *testing.T) {
	in := refusal(codes.NotFound, commonv1.Reason_REASON_ACCOUNT_NOT_FOUND, "x")
	if got := failed("op", in); ReasonOf(got) != commonv1.Reason_REASON_ACCOUNT_NOT_FOUND {
		t.Fatalf("a refusal must pass through unchanged, got %v", got)
	}
	if got := failed("op", context.DeadlineExceeded); status.Code(got) != codes.DeadlineExceeded {
		t.Fatalf("got %v, want DeadlineExceeded", got)
	}
}

func TestFailed_BalanceOverflowIsInvalidPosting(t *testing.T) {
	err := failed("post transaction", &pgconn.PgError{Code: "22003", Message: "bigint out of range"})
	if status.Code(err) != codes.InvalidArgument || ReasonOf(err) != commonv1.Reason_REASON_INVALID_POSTING {
		t.Fatalf("got %v (reason %s)", err, ReasonOf(err))
	}
}

// A deadlock victim or a serialization failure rolled back cleanly, so a retry with the same key is safe.
func TestFailed_DeadlockAndSerializationFailureAreAborted(t *testing.T) {
	for _, sqlstate := range []string{pgDeadlock, pgSerializationFailure} {
		err := failed("post transaction", fmt.Errorf("commit: %w", &pgconn.PgError{Code: sqlstate, Message: "deadlock detected"}))
		if status.Code(err) != codes.Aborted || ReasonOf(err) != commonv1.Reason_REASON_UNSPECIFIED {
			t.Errorf("sqlstate %s: got %v (reason %s), want Aborted with no reason", sqlstate, err, ReasonOf(err))
		}
	}
}
