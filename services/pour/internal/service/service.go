// Package service implements pour.v1.PourService: it starts the day close on Temporal, reads its outcome from pour's
// database, and gives the operator the ways out of a blocked settlement.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/settlementkey"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

const (
	dateLayout = "2006-01-02"
	// maxListDays bounds one ListBatches call to a year of days.
	maxListDays = 366
)

// Service is the PourService server.
type Service struct {
	pourv1.UnimplementedPourServiceServer
	pool      *pgxpool.Pool
	temporal  client.Client
	taskQueue string
	clock     clock.Clock
	treasury  treasuryv1.TreasuryServiceClient
}

// New returns the server. taskQueue is where DailyClose runs start; treasury answers ResolveUnverified.
func New(pool *pgxpool.Pool, tc client.Client, taskQueue string, clk clock.Clock, treasury treasuryv1.TreasuryServiceClient) *Service {
	return &Service{pool: pool, temporal: tc, taskQueue: taskQueue, clock: clk, treasury: treasury}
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

// CloseNow runs the CloseNow workflow under the nominal time's workflow ID and waits for the date it closed. As in
// CloseDay, Temporal hands back the running or completed run for that ID, so a repeat cuts once and answers alike; a
// deadline that passes first leaves the run going, and the caller's retry joins it.
func (s *Service) CloseNow(ctx context.Context, req *pourv1.CloseNowRequest) (*pourv1.CloseNowResponse, error) {
	ts := req.GetNominalTime()
	if !ts.IsValid() || ts.GetSeconds() <= 0 { // unset, or the proto default of 1970
		return nil, status.Error(codes.InvalidArgument, "nominal_time is required")
	}
	// The cut key holds whole seconds, so the workflow does too: two times in one second are one close.
	nominal := ts.AsTime().UTC().Truncate(time.Second)
	run, err := s.temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                    dayclose.CloseNowWorkflowID(nominal),
		TaskQueue:             s.taskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, dayclose.CloseNow, nominal)
	if err != nil {
		slog.Warn("pour: start close now", "nominal_time", nominal, "err", err)
		return nil, status.Error(codes.Unavailable, "could not start the close; retry")
	}
	var date string
	if err := run.Get(ctx, &date); err != nil {
		slog.Warn("pour: close now", "nominal_time", nominal, "err", err)
		return nil, status.Error(codes.Unavailable, "the close has not started yet; retry with the same nominal time")
	}
	return &pourv1.CloseNowResponse{BusinessDate: date, WorkflowId: dayclose.WorkflowID(date)}, nil
}

// GetCloseSchedule describes the daily-close schedule; a schedule Temporal does not have is none.
func (s *Service) GetCloseSchedule(ctx context.Context, _ *pourv1.GetCloseScheduleRequest) (*pourv1.GetCloseScheduleResponse, error) {
	d, err := s.temporal.ScheduleClient().GetHandle(ctx, dayclose.ScheduleID).Describe(ctx)
	var none *serviceerror.NotFound
	if errors.As(err, &none) {
		return &pourv1.GetCloseScheduleResponse{}, nil
	}
	if err != nil {
		slog.Warn("pour: describe the daily-close schedule", "err", err)
		return nil, status.Error(codes.Unavailable, "could not read the daily-close schedule; retry")
	}
	out := &pourv1.GetCloseScheduleResponse{Scheduled: true, Paused: d.Schedule.State != nil && d.Schedule.State.Paused}
	if next := d.Info.NextActionTimes; len(next) > 0 && !out.Paused {
		out.NextCloseTime = timestamppb.New(next[0])
	}
	return out, nil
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
	err = s.temporal.SignalWorkflow(ctx, dayclose.WorkflowID(req.GetBusinessDate()), "", dayclose.ResumeSignal, deref(b.TransferIntentKey))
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

// RetrySettlement moves a day whose settlement transfer failed or was cancelled to its next intent and signals the run
// to send it. Under the batch's row lock: the key's n equal to the current intent's number is a repeat (it signals
// again and changes nothing); n one above it, with the batch blocked by transfer_failed or transfer_cancelled, applies
// the retry; anything else is FailedPrecondition. The block reason is pour's record of treasury's verdict, so no
// treasury call is made under the lock. The signal is sent before the commit, so a committed retry has always reached
// the run; a failed signal rolls the retry back.
func (s *Service) RetrySettlement(ctx context.Context, req *pourv1.RetrySettlementRequest) (*pourv1.RetrySettlementResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.GetNote()) == "" {
		return nil, status.Error(codes.InvalidArgument, "note must say why the day is paid again")
	}
	rest, isRetry := strings.CutPrefix(req.GetIdempotencyKey(), "retry:")
	keyDate, n, ok := settlementkey.Parse("settlement:" + rest)
	if !isRetry || !ok || keyDate != req.GetBusinessDate() || n < 2 {
		return nil, status.Error(codes.InvalidArgument, `idempotency_key must be "retry:<business_date>:<n>" with n >= 2`)
	}
	next := settlementkey.Key(req.GetBusinessDate(), n)
	signal := func() error {
		return s.temporal.SignalWorkflow(ctx, dayclose.WorkflowID(req.GetBusinessDate()), "", dayclose.ResumeSignal, next)
	}
	var b db.SettlementBatch
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if b, err = q.LockBatch(ctx, date); err != nil {
			return err
		}
		_, current, _ := settlementkey.Parse(deref(b.TransferIntentKey))
		reason := deref(b.BlockReason)
		switch {
		case n == current:
			var gone *serviceerror.NotFound // the run may have finished since the retry applied
			if err := signal(); err != nil && !errors.As(err, &gone) {
				return signalUnavailable(req.GetBusinessDate(), err)
			}
			return nil
		case current == 0 || n != current+1 || b.Status != "blocked" || (reason != "transfer_failed" && reason != "transfer_cancelled"):
			return status.Error(codes.FailedPrecondition, "the batch's transfer is not failed or cancelled, or the key is not its next retry")
		}
		if _, err := q.RetryBatch(ctx, db.RetryBatchParams{TransferIntentKey: &next, Now: s.clock.Now(), BusinessDate: date}); err != nil {
			return err
		}
		var gone *serviceerror.NotFound
		if err := signal(); errors.As(err, &gone) {
			return status.Error(codes.FailedPrecondition, "no run waits for this date")
		} else if err != nil {
			return signalUnavailable(req.GetBusinessDate(), err)
		}
		b, err = q.GetBatch(ctx, date)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	if _, isStatus := status.FromError(err); err != nil && !isStatus {
		return nil, internal("retry settlement", err)
	}
	if err != nil {
		return nil, err
	}
	slog.Info("pour: retry settlement", "business_date", req.GetBusinessDate(), "idempotency_key", req.GetIdempotencyKey(),
		"transfer_intent_key", next, "note", req.GetNote())
	return &pourv1.RetrySettlementResponse{Batch: batchOf(b)}, nil
}

// ResolveUnverified asks treasury to settle the batch's unverified transfer by its nonce (CancelUnverified), then
// signals the run, which waits for the transfer to end. Treasury never sends a second cancel for one transfer, so pour
// stores nothing: the key, made from the note, and the note are logged.
func (s *Service) ResolveUnverified(ctx context.Context, req *pourv1.ResolveUnverifiedRequest) (*pourv1.ResolveUnverifiedResponse, error) {
	date, err := parseDate(req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(req.GetNote()))
	if strings.TrimSpace(req.GetNote()) == "" || req.GetIdempotencyKey() != "resolve-unverified:"+req.GetBusinessDate()+":"+hex.EncodeToString(sum[:]) {
		return nil, status.Error(codes.InvalidArgument, `note is required and idempotency_key must be "resolve-unverified:<business_date>:<hex sha256 of note>"`)
	}
	q := db.New(s.pool)
	b, err := q.GetBatch(ctx, date)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	if err != nil {
		return nil, internal("resolve unverified", err)
	}
	intent := deref(b.TransferIntentKey)
	if intent == "" {
		return nil, status.Error(codes.FailedPrecondition, "the batch has no settlement transfer")
	}
	slog.Info("pour: resolve unverified", "business_date", req.GetBusinessDate(), "idempotency_key", req.GetIdempotencyKey(),
		"transfer_intent_key", intent, "note", req.GetNote())
	res, err := s.treasury.CancelUnverified(ctx, &treasuryv1.CancelUnverifiedRequest{IntentKey: intent})
	switch status.Code(err) {
	case codes.OK:
	case codes.FailedPrecondition, codes.NotFound:
		return nil, status.Error(codes.FailedPrecondition, status.Convert(err).Message())
	default:
		slog.Warn("pour: cancel unverified", "transfer_intent_key", intent, "err", err)
		return nil, status.Error(codes.Unavailable, "treasury did not answer; retry")
	}
	err = s.temporal.SignalWorkflow(ctx, dayclose.WorkflowID(req.GetBusinessDate()), "", dayclose.ResumeSignal, intent)
	var gone *serviceerror.NotFound // a run that has ended has nothing to wake; treasury still ends the transfer
	if err != nil && !errors.As(err, &gone) {
		return nil, signalUnavailable(req.GetBusinessDate(), err)
	}
	if b, err = q.GetBatch(ctx, date); err != nil {
		return nil, internal("resolve unverified", err)
	}
	return &pourv1.ResolveUnverifiedResponse{
		Batch: batchOf(b), TransferStatus: res.GetTransfer().GetStatus(), CancelIntentKey: res.GetCancelIntentKey(),
	}, nil
}

func signalUnavailable(businessDate string, err error) error {
	slog.Warn("pour: signal day close", "business_date", businessDate, "err", err)
	return status.Error(codes.Unavailable, "could not signal the day close; retry")
}

// ListClearingRecords returns the records of the date's accepted file in seq order, or, with a lifecycle, that
// payment's records from every accepted file (the date then narrows them). Without a lifecycle the date is required.
func (s *Service) ListClearingRecords(ctx context.Context, req *pourv1.ListClearingRecordsRequest) (*pourv1.ListClearingRecordsResponse, error) {
	var params db.ListAcceptedRecordsParams
	if lc := req.GetLifecycleId(); lc != "" {
		params.LifecycleID = &lc
	}
	if d := req.GetBusinessDate(); d != "" || params.LifecycleID == nil {
		date, err := parseDate(d)
		if err != nil {
			return nil, err
		}
		params.BusinessDate = pgtype.Date{Time: date, Valid: true}
	}
	rows, err := db.New(s.pool).ListAcceptedRecords(ctx, params)
	if err != nil {
		return nil, internal("list clearing records", err)
	}
	out := make([]*pourv1.ClearingRecord, len(rows))
	for i, r := range rows {
		out[i] = &pourv1.ClearingRecord{
			FileId: r.FileID.String(), Seq: r.Seq, LifecycleId: r.LifecycleID, Kind: r.Kind, AmountMinor: r.AmountMinor,
			Currency: r.Currency, InterchangeMinor: r.InterchangeMinor, Final: r.Final, Status: r.Status,
			MatchKind: deref(r.MatchKind), LedgerTransactionId: deref(r.LedgerTxID), BusinessDate: r.BusinessDate.Format(dateLayout),
		}
	}
	return &pourv1.ListClearingRecordsResponse{Records: out}, nil
}

// ListBatches returns the batches whose business date is in [from, to], newest first. It only reads.
func (s *Service) ListBatches(ctx context.Context, req *pourv1.ListBatchesRequest) (*pourv1.ListBatchesResponse, error) {
	from, err := parseDate(req.GetFrom())
	if err != nil {
		return nil, err
	}
	to, err := parseDate(req.GetTo())
	if err != nil {
		return nil, err
	}
	if to.Before(from) || to.Sub(from) > maxListDays*24*time.Hour {
		return nil, status.Errorf(codes.InvalidArgument, "from must not be after to, and the range must be at most %d days", maxListDays)
	}
	rows, err := db.New(s.pool).ListBatches(ctx, db.ListBatchesParams{FromDate: from, ToDate: to})
	if err != nil {
		return nil, internal("list batches", err)
	}
	out := make([]*pourv1.Batch, len(rows))
	for i, b := range rows {
		out[i] = batchOf(b)
	}
	return &pourv1.ListBatchesResponse{Batches: out}, nil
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
		TxHash: deref(b.TxHash), UpdatedAt: timestamppb.New(b.UpdatedAt),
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
