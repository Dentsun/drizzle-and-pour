// Package service implements pour.v1.PourService: it starts the day close on Temporal and reads its outcome from
// pour's database.
package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

const dateLayout = "2006-01-02"

// Service is the PourService server.
type Service struct {
	pourv1.UnimplementedPourServiceServer
	pool      *pgxpool.Pool
	temporal  client.Client
	taskQueue string
	clock     clock.Clock
}

// New returns the server. taskQueue is where DailyClose runs start.
func New(pool *pgxpool.Pool, tc client.Client, taskQueue string, clk clock.Clock) *Service {
	return &Service{pool: pool, temporal: tc, taskQueue: taskQueue, clock: clk}
}

// CloseDay starts the date's DailyClose run and returns its batch without waiting. With the reuse policy below and
// WorkflowExecutionErrorWhenAlreadyStarted left false, Temporal returns the running or completed run instead of an
// error, so the date is the idempotency key. The batch is reset to running only for a run ID it has not seen.
func (s *Service) CloseDay(ctx context.Context, req *pourv1.CloseDayRequest) (*pourv1.CloseDayResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	run, err := s.temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                    dayclose.WorkflowID(req.GetBusinessDate()),
		TaskQueue:             s.taskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, dayclose.DailyClose, req.GetBusinessDate())
	if err != nil {
		slog.Warn("pour: start day close", "business_date", req.GetBusinessDate(), "err", err)
		return nil, status.Error(codes.Unavailable, "could not start the day close; retry")
	}
	q := db.New(s.pool)
	if err := q.StartBatch(ctx, db.StartBatchParams{BusinessDate: date, RunID: run.GetRunID(), Now: s.clock.Now()}); err != nil {
		return nil, internal("close day", err)
	}
	b, err := q.GetBatch(ctx, date)
	if err != nil {
		return nil, internal("close day", err)
	}
	return &pourv1.CloseDayResponse{Batch: batchOf(b)}, nil
}

// GetBatch returns the date's batch, or NotFound when the date was never closed.
func (s *Service) GetBatch(ctx context.Context, req *pourv1.GetBatchRequest) (*pourv1.GetBatchResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	b, err := db.New(s.pool).GetBatch(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	if err != nil {
		return nil, internal("get batch", err)
	}
	return &pourv1.GetBatchResponse{Batch: batchOf(b)}, nil
}

// ResumeDay signals the date's blocked run to check again and returns the batch without waiting. Only a batch that is
// blocked, and not by a bad file (that run failed and nothing waits), is signalled; the batch stays blocked while the
// run re-checks, so repeats and concurrent calls all signal and answer alike. A run Temporal no longer has (one that
// completed blocked before runs waited) is FailedPrecondition, never Unavailable, so callers do not retry forever.
func (s *Service) ResumeDay(ctx context.Context, req *pourv1.ResumeDayRequest) (*pourv1.ResumeDayResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	q := db.New(s.pool)
	b, err := q.GetBatch(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	if err != nil {
		return nil, internal("resume day", err)
	}
	if b.Status != "blocked" || deref(b.BlockReason) == dayclose.BadFileType {
		return nil, status.Error(codes.FailedPrecondition, "the batch is not blocked by a step that waits for a resume")
	}
	err = s.temporal.SignalWorkflow(ctx, dayclose.WorkflowID(req.GetBusinessDate()), "", dayclose.ResumeSignal, nil)
	var gone *serviceerror.NotFound
	if errors.As(err, &gone) {
		return nil, status.Error(codes.FailedPrecondition, "no run waits for this date")
	}
	if err != nil {
		slog.Warn("pour: resume day", "business_date", req.GetBusinessDate(), "err", err)
		return nil, status.Error(codes.Unavailable, "could not signal the day close; retry")
	}
	if b, err = q.GetBatch(ctx, date); err != nil {
		return nil, internal("resume day", err)
	}
	return &pourv1.ResumeDayResponse{Batch: batchOf(b)}, nil
}

// ListClearingRecords returns the records of the date's accepted file in seq order.
func (s *Service) ListClearingRecords(ctx context.Context, req *pourv1.ListClearingRecordsRequest) (*pourv1.ListClearingRecordsResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	rows, err := db.New(s.pool).ListAcceptedRecords(ctx, date)
	if err != nil {
		return nil, internal("list clearing records", err)
	}
	out := make([]*pourv1.ClearingRecord, len(rows))
	for i, r := range rows {
		out[i] = &pourv1.ClearingRecord{
			FileId: r.FileID.String(), Seq: r.Seq, LifecycleId: r.LifecycleID, Kind: r.Kind, AmountMinor: r.AmountMinor,
			Currency: r.Currency, InterchangeMinor: r.InterchangeMinor, Final: r.Final, Status: r.Status,
			MatchKind: deref(r.MatchKind), LedgerTransactionId: deref(r.LedgerTxID),
		}
	}
	return &pourv1.ListClearingRecordsResponse{Records: out}, nil
}

func parseDate(s string) (time.Time, error) {
	d, err := time.Parse(dateLayout, s)
	if err != nil {
		return time.Time{}, status.Error(codes.InvalidArgument, "business_date must be YYYY-MM-DD")
	}
	return d, nil
}

func batchOf(b db.SettlementBatch) *pourv1.Batch {
	out := &pourv1.Batch{
		BusinessDate: b.BusinessDate.Format(dateLayout), Status: b.Status, RecordCount: b.RecordCount, NetMinor: b.NetMinor,
		AdviceNetMinor: b.AdviceNetMinor, BlockReason: deref(b.BlockReason), TransferIntentKey: deref(b.TransferIntentKey),
		TxHash: deref(b.TxHash),
	}
	if b.FileID != nil {
		out.FileId = b.FileID.String()
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func internal(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("pour call failed", "op", op, "err", err)
	return status.Error(codes.Internal, op+" failed")
}
