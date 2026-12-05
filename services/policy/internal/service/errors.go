package service

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
)

const (
	pgDeadlock             = "40P01"
	pgSerializationFailure = "40001"
)

// refusal returns a status error whose details carry the typed Reason.
func refusal(code codes.Code, reason commonv1.Reason, msg string) error {
	st := status.New(code, msg)
	if withDetail, err := st.WithDetails(&policyv1.PolicyError{Reason: reason}); err == nil {
		st = withDetail
	}
	return st.Err()
}

func invalid(msg string) error {
	return refusal(codes.InvalidArgument, commonv1.Reason_REASON_UNSPECIFIED, msg)
}

// ReasonOf returns the Reason carried by a refusal, or REASON_UNSPECIFIED when there is none.
func ReasonOf(err error) commonv1.Reason {
	for _, d := range status.Convert(err).Details() {
		if pe, ok := d.(*policyv1.PolicyError); ok {
			return pe.GetReason()
		}
	}
	return commonv1.Reason_REASON_UNSPECIFIED
}

// failed turns whatever a transaction body or the commit returned into a status error. Status errors pass through; a
// deadlock or serialization failure becomes ABORTED, the one status a caller may retry with the same request.
func failed(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == pgDeadlock || pgErr.Code == pgSerializationFailure) {
		slog.Warn("policy call aborted", "op", op, "err", err)
		return status.Error(codes.Aborted, op+" aborted by the database; it rolled back, so retry the same request")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("policy call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
