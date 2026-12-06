package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/posting"
)

// Postgres error codes and the constraint names the service reacts to (see the migration).
const (
	pgUniqueViolation = "23505"
	pgForeignKey      = "23503"
	pgCheckViolation  = "23514"
	pgOutOfRange      = "22003"

	pgDeadlock             = "40P01"
	pgSerializationFailure = "40001"

	constraintReversesFK = "transactions_reverses_fkey"
)

// refusal returns a status error whose details carry the typed Reason.
func refusal(code codes.Code, reason commonv1.Reason, msg string) error {
	st := status.New(code, msg)
	if withDetail, err := st.WithDetails(&ledgerv1.LedgerError{Reason: reason}); err == nil {
		st = withDetail
	}
	return st.Err()
}

// ReasonOf returns the Reason carried by a refusal, or REASON_UNSPECIFIED when there is none.
func ReasonOf(err error) commonv1.Reason {
	for _, d := range status.Convert(err).Details() {
		if le, ok := d.(*ledgerv1.LedgerError); ok {
			return le.GetReason()
		}
	}
	return commonv1.Reason_REASON_UNSPECIFIED
}

// postingRefusal maps a posting.Validate error to its Reason.
func postingRefusal(err error) error {
	reason := commonv1.Reason_REASON_INVALID_POSTING
	if errors.Is(err, posting.ErrUnbalanced) {
		reason = commonv1.Reason_REASON_UNBALANCED
	}
	return refusal(codes.InvalidArgument, reason, err.Error())
}

func pgError(err error) *pgconn.PgError {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr
	}
	return nil
}

func violates(err error, sqlstate, constraint string) bool {
	pgErr := pgError(err)
	return pgErr != nil && pgErr.Code == sqlstate && pgErr.ConstraintName == constraint
}

// failed turns whatever a transaction body or the commit returned into a status error. Status errors pass
// through; the commit-time balance trigger (the backstop behind posting.Validate) becomes UNBALANCED; a deadlock
// or serialization failure becomes ABORTED, the one status a caller may retry with the same key.
func failed(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if pgErr := pgError(err); pgErr != nil && pgErr.Code == pgCheckViolation && strings.Contains(pgErr.Message, "is unbalanced") {
		return refusal(codes.InvalidArgument, commonv1.Reason_REASON_UNBALANCED, pgErr.Message)
	}
	if pgErr := pgError(err); pgErr != nil && pgErr.Code == pgOutOfRange {
		return refusal(codes.InvalidArgument, commonv1.Reason_REASON_INVALID_POSTING, "a balance would leave the int64 range")
	}
	if pgErr := pgError(err); pgErr != nil && (pgErr.Code == pgDeadlock || pgErr.Code == pgSerializationFailure) {
		slog.Warn("ledger call aborted", "op", op, "err", err)
		return status.Error(codes.Aborted, op+" aborted by the database; it rolled back, so retry with the same idempotency key")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("ledger call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
