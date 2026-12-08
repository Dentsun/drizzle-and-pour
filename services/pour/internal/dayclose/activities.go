package dayclose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/otel"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/db"
)

const (
	dateLayout = "2006-01-02"
	// BadFileType is the application error type of a rejected clearing file. It is not retryable, so the run fails
	// and a close with a corrected file may start a new one.
	BadFileType = "bad_file"
)

// Activities are DailyClose's steps. Temporal keeps every activity input and output in the run's history, so they
// carry IDs and hashes only, never file bytes or card numbers.
type Activities struct {
	Pool          *pgxpool.Pool
	HTTP          *http.Client
	NetworkSimURL string
	PANKey        []byte
	Clock         clock.Clock
	Ledger        ledgerv1.LedgerServiceClient
	Policy        policyv1.PolicyServiceClient
	Treasury      treasuryv1.TreasuryServiceClient
	Recon         reconv1.ReconServiceClient
	// NetworkConfirmTimeout bounds how long ConfirmSettled waits for network-sim to confirm the day's payment.
	NetworkConfirmTimeout time.Duration
	// Crash, when set, is the chaos tests' crash point in PostRecords: it gets the key of the CrashAfter-th pending
	// record (half of them when CrashAfter is 0) after the ledger commits that record and before pour marks it posted.
	Crash      func(key string)
	CrashAfter int
}

// FileRef names a stored clearing file: pour's own file ID, its business date and the hex sha256 of the body as served.
type FileRef struct {
	FileID, BusinessDate, SHA256 string
}

// FetchFile downloads the date's clearing file from network-sim and stores it once per distinct body: the stored copy
// holds card HMACs, never the numbers. A body that cannot be parsed is stored without its bytes, for ValidateFile to
// reject. Any answer but 200 (404 until the date is cut) is a retryable error.
func (a *Activities) FetchFile(ctx context.Context, businessDate string) (FileRef, error) {
	date, err := time.Parse(dateLayout, businessDate)
	if err != nil {
		return FileRef{}, temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	raw, err := a.download(ctx, businessDate)
	if err != nil {
		return FileRef{}, err
	}
	sum := sha256.Sum256(raw)
	ref := FileRef{BusinessDate: businessDate, SHA256: hex.EncodeToString(sum[:])}
	params := db.InsertFileParams{BusinessDate: date, Sha256: ref.SHA256, Now: a.Clock.Now()}
	if stored, bodySHA, ok := intake(raw, a.PANKey); ok {
		params.Bytes, params.BodySha256 = stored, &bodySHA
	}
	q := db.New(a.Pool)
	id, err := q.InsertFile(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		id, err = q.GetFileIDByHash(ctx, db.GetFileIDByHashParams{BusinessDate: date, Sha256: ref.SHA256})
	}
	if err != nil {
		return FileRef{}, fmt.Errorf("store clearing file for %s: %w", businessDate, err)
	}
	ref.FileID = id.String()
	return ref, nil
}

// download never puts the body in an error: it holds card numbers.
func (a *Activities) download(ctx context.Context, businessDate string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.NetworkSimURL+"/v1/clearing-files/"+businessDate, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch clearing file for %s: %w", businessDate, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch clearing file for %s: network-sim answered %d", businessDate, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read clearing file for %s: %w", businessDate, err)
	}
	return raw, nil
}

// ValidateFile checks the stored file's checksum, record count and totals. A good file is marked validated, its records
// are stored as pending and the batch points to it. A bad one is marked rejected, publishes one clearing.exception,
// blocks the batch and returns the non-retryable BadFileType. A retry after either outcome committed changes nothing
// but the batch's run, and returns the same result.
func (a *Activities) ValidateFile(ctx context.Context, ref FileRef) error {
	date, err := time.Parse(dateLayout, ref.BusinessDate)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("business date must be YYYY-MM-DD", "bad_date", nil)
	}
	fileID, err := uuid.Parse(ref.FileID)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("file ID must be a UUID", "bad_file_id", nil)
	}
	runID := activity.GetInfo(ctx).WorkflowExecution.RunID
	now := a.Clock.Now()

	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	f, err := q.LockFile(ctx, db.LockFileParams{ID: fileID, BusinessDate: date})
	if err != nil {
		return fmt.Errorf("lock clearing file %s: %w", ref.FileID, err)
	}
	if f.Status == "validated" || f.Status == "processed" {
		return nil
	}
	records, detail := validate(f.Bytes, f.BodySha256, ref.BusinessDate)
	// No settlement.blocked: the run fails instead of waiting, and a corrected file starts a new one.
	reason := BadFileType
	block := db.BlockBatchParams{BusinessDate: date, BlockReason: &reason, RunID: runID, Now: now}
	switch {
	case f.Status == "rejected":
		if _, err := q.BlockBatch(ctx, block); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return rejection(ref, detail)
	case detail != "":
		if err := q.SetFileStatus(ctx, db.SetFileStatusParams{ID: fileID, Status: "rejected", Now: now}); err != nil {
			return err
		}
		if _, err := q.BlockBatch(ctx, block); err != nil {
			return err
		}
		ev, err := outbox.Enveloped("clearing", ref.BusinessDate, "clearing.exception", now, otel.Traceparent(ctx), &eventsv1.ClearingException{
			BusinessDate: ref.BusinessDate, Type: BadFileType, FileId: ref.FileID, Detail: detail,
		})
		if err != nil {
			return err
		}
		if err := outbox.Insert(ctx, tx, ev); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return rejection(ref, detail)
	}

	// A second accepted file for the date fails the partial unique index. That is a bug, not a bad file, so it
	// retries and nothing posts.
	if err := q.SetFileStatus(ctx, db.SetFileStatusParams{ID: fileID, Status: "validated", Now: now}); err != nil {
		return fmt.Errorf("accept clearing file %s: %w", ref.FileID, err)
	}
	rows := make([]db.InsertRecordsParams, len(records))
	for i, r := range records {
		rows[i] = db.InsertRecordsParams{
			FileID: fileID, Seq: r.Seq, LifecycleID: r.LifecycleID, Kind: r.Kind, PanHmac: r.PANHMAC, AmountMinor: r.AmountMinor,
			Currency: r.Currency, InterchangeMinor: r.InterchangeMinor, Final: r.Final, Mcc: r.MCC, Merchant: r.Merchant,
			ApprovalCode: r.ApprovalCode, Status: "pending", CreatedAt: now, UpdatedAt: now,
		}
	}
	if _, err := q.InsertRecords(ctx, rows); err != nil {
		return fmt.Errorf("store records of clearing file %s: %w", ref.FileID, err)
	}
	if err := q.AcceptFileIntoBatch(ctx, db.AcceptFileIntoBatchParams{
		BusinessDate: date, FileID: &fileID, RecordCount: int32(len(records)), RunID: runID, Now: now, //nolint:gosec // G115: a 64 MiB file holds far fewer than 2^31 lines
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func rejection(ref FileRef, detail string) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf("clearing file %s for %s rejected: %s", ref.FileID, ref.BusinessDate, detail), BadFileType, nil)
}
