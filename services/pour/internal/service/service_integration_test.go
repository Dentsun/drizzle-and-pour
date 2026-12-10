//go:build integration

package service_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/service"
)

func TestMain(m *testing.M) { os.Exit(pourtest.Main(m)) }

type env struct {
	db       *pourtest.DB
	sim      *pourtest.NetworkSim
	tc       client.Client
	svc      *service.Service
	date     string
	secret   []byte
	ledger   *pourtest.FakeLedger
	policy   *pourtest.FakePolicy
	treasury *pourtest.FakeTreasury
}

const settlementAddress = "0x00000000000000000000000000000000000000a4"

// newEnv starts a worker with the real activities on its own task queue, against the Compose Temporal. The date is
// random in 2200-2299 because Temporal keeps workflow IDs across test runs and the ID is fixed by the date. The
// records(t) day nets to zero, so network-sim advises 0 and confirms the day: the fake clock never reaches the confirm
// timeout. A run still open when the test ends is terminated.
func newEnv(t *testing.T) *env {
	t.Helper()
	tc := pourtest.Temporal(t)
	e := &env{db: pourtest.New(t), sim: pourtest.StartNetworkSim(t), tc: tc,
		date:   time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.IntN(36500)).Format("2006-01-02"), //nolint:gosec // G404: spreads test dates, not a secret
		secret: pourtest.HMACSecret(t), ledger: pourtest.NewFakeLedger(), policy: pourtest.NewFakePolicy(), treasury: pourtest.NewFakeTreasury()}
	e.sim.ServeAdvice(e.date, 0, settlementAddress)
	e.sim.Settle(e.date, "0xsettled")
	e.treasury.SetBalance(1_000_000)
	e.treasury.AutoConfirm()
	pool := e.db.AppPool(2)
	clk := clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC))
	queue := "pour-test-" + uuid.NewString()
	w := worker.New(tc, queue, worker.Options{})
	w.RegisterWorkflow(dayclose.DailyClose)
	w.RegisterWorkflow(dayclose.CloseNow)
	w.RegisterActivity(&dayclose.Activities{
		Pool: pool, HTTP: &http.Client{Timeout: 10 * time.Second}, NetworkSimURL: e.sim.URL, PANKey: e.secret, Clock: clk,
		Ledger: e.ledger, Policy: e.policy, Treasury: e.treasury, Recon: pourtest.NewFakeRecon(), NetworkConfirmTimeout: 10 * time.Minute,
	})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	t.Cleanup(func() {
		_ = tc.TerminateWorkflow(context.Background(), dayclose.WorkflowID(e.date), "", "test ended")
	})
	e.svc = service.New(pool, tc, queue, clk, e.treasury)
	return e
}

// waitStatus polls GetBatch until the batch has status, for up to a minute.
func (e *env) waitStatus(t *testing.T, want string) *pourv1.Batch {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		r, err := e.svc.GetBatch(t.Context(), &pourv1.GetBatchRequest{BusinessDate: e.date})
		if err == nil && r.GetBatch().GetStatus() == want {
			return r.GetBatch()
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch %v (%v), want %s", r.GetBatch(), err, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (e *env) resume(t *testing.T) (*pourv1.Batch, error) {
	t.Helper()
	r, err := e.svc.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: e.date})
	return r.GetBatch(), err
}

// records builds a purchase, a purchase and a refund, each on its own card, registers every card with policy and its
// ledger account, and scripts each purchase as matched, so a good file posts with no exception.
func (e *env) records(t *testing.T) []pourtest.Record {
	t.Helper()
	var out []pourtest.Record
	for i, kind := range []string{"purchase", "purchase", "refund"} {
		number, err := pan.Generate(nil)
		if err != nil {
			t.Fatal(err)
		}
		r := pourtest.Record{Seq: int32(i + 1), LifecycleID: uuid.NewString(), Kind: kind, PAN: number,
			AmountMinor: int64(100 * (i + 1)), Currency: "USD", Final: true, MCC: "5814", Merchant: "Coffee"}
		account, ledgerID := uuid.NewString(), uuid.NewString()
		e.policy.AddCard(pan.Hash(e.secret, number), account, ledgerID)
		e.ledger.AddAccount(ledgerID, "customer:"+account)
		e.ledger.Reply(r.LifecycleID, ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
		out = append(out, r)
	}
	return out
}

func (e *env) close(t *testing.T) *pourv1.Batch {
	t.Helper()
	r, err := e.svc.CloseDay(t.Context(), &pourv1.CloseDayRequest{BusinessDate: e.date})
	if err != nil {
		t.Fatalf("CloseDay: %v", err)
	}
	return r.GetBatch()
}

// wait blocks until the date's latest run ends and returns its error.
func (e *env) wait(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return e.tc.GetWorkflow(ctx, dayclose.WorkflowID(e.date), "").Get(ctx, nil)
}

func (e *env) runID(t *testing.T) string {
	t.Helper()
	d, err := e.tc.DescribeWorkflowExecution(t.Context(), dayclose.WorkflowID(e.date), "")
	if err != nil {
		t.Fatal(err)
	}
	return d.GetWorkflowExecutionInfo().GetExecution().GetRunId()
}

func (e *env) batch(t *testing.T) *pourv1.Batch {
	t.Helper()
	r, err := e.svc.GetBatch(t.Context(), &pourv1.GetBatchRequest{BusinessDate: e.date})
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	return r.GetBatch()
}

func (e *env) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// closeOnce is one close; the result names the batch by its date, because its status moves while the run goes on.
func (e *env) closeOnce(t *testing.T) func() (string, error) {
	return func() (string, error) {
		r, err := e.svc.CloseDay(t.Context(), &pourv1.CloseDayRequest{BusinessDate: e.date})
		return r.GetBatch().GetBusinessDate(), err
	}
}

func (e *env) requireOneEffect(t *testing.T) {
	t.Helper()
	if err := e.wait(t); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := e.sim.Gets(e.date); n != 1 {
		t.Fatalf("network-sim served the date %d times, want 1", n)
	}
	if n := e.count(t, `select count(*) from settlement_batches`); n != 1 {
		t.Fatalf("%d batch rows, want 1", n)
	}
	if n := e.count(t, `select count(*) from clearing_files`); n != 1 {
		t.Fatalf("%d file rows, want 1", n)
	}
}

func TestCloseDay_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	idempotencytest.Duplicate(t, e.closeOnce(t))
	e.requireOneEffect(t)
}

func TestCloseDay_Concurrent(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	idempotencytest.Concurrent(t, 5, e.closeOnce(t))
	e.requireOneEffect(t)
}

func TestDailyClose_SecondRunAfterSuccess_ReturnsExisting(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	e.close(t)
	if err := e.wait(t); err != nil {
		t.Fatal(err)
	}
	first, run := e.batch(t), e.runID(t)
	if first.GetStatus() != "settled" {
		t.Fatalf("batch %q after the run, want settled", first.GetStatus())
	}
	again := e.close(t)
	if again.GetStatus() != "settled" {
		t.Fatalf("second close replied %q, want the settled batch as it is", again.GetStatus())
	}
	if again.GetFileId() == "" || again.GetFileId() != first.GetFileId() {
		t.Fatalf("second close file %q, want the first run's %q", again.GetFileId(), first.GetFileId())
	}
	if n := e.sim.Gets(e.date); n != 1 {
		t.Fatalf("network-sim served the date %d times, want 1", n)
	}
	if got := e.runID(t); got != run {
		t.Fatalf("run ID %s after the second close, want %s", got, run)
	}
}

func TestDailyClose_RerunAfterRejectedFile_Allowed(t *testing.T) {
	e := newEnv(t)
	recs := e.records(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, recs, pourtest.BadTotal))
	e.close(t)
	var appErr *temporal.ApplicationError
	if err := e.wait(t); !errors.As(err, &appErr) || appErr.Type() != dayclose.BadFileType {
		t.Fatalf("first run: %v, want %s", err, dayclose.BadFileType)
	}
	if got := e.batch(t).GetStatus(); got != "blocked" {
		t.Fatalf("batch %q after the rejection, want blocked", got)
	}

	e.sim.Serve(e.date, pourtest.File(t, e.date, recs, nil))
	if got := e.close(t).GetStatus(); got != "running" {
		t.Fatalf("close after the rejection replied %q, want running", got)
	}
	if err := e.wait(t); err != nil {
		t.Fatalf("second run: %v", err)
	}
	var validated string
	if err := e.db.Owner.QueryRow(t.Context(), `select id::text from clearing_files where status = 'processed'`).Scan(&validated); err != nil {
		t.Fatal(err)
	}
	if got := e.batch(t).GetFileId(); got != validated {
		t.Fatalf("batch file %q, want the accepted file %q", got, validated)
	}
	if n := e.count(t, `select count(*) from clearing_files`); n != 2 {
		t.Fatalf("%d file rows, want 2", n)
	}
	if n := e.count(t, `select count(*) from outbox where event_type = 'clearing.exception'`); n != 1 {
		t.Fatalf("%d exceptions, want 1", n)
	}
	list, err := e.svc.ListClearingRecords(t.Context(), &pourv1.ListClearingRecordsRequest{BusinessDate: e.date})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetRecords()) != len(recs) {
		t.Fatalf("%d records listed, want %d", len(list.GetRecords()), len(recs))
	}
	for i, r := range list.GetRecords() {
		if r.GetFileId() != validated || r.GetSeq() != recs[i].Seq || r.GetLifecycleId() != recs[i].LifecycleID || r.GetStatus() != "posted" {
			t.Fatalf("record %d = %v, want seq %d of file %s, posted", i, r, recs[i].Seq, validated)
		}
	}
}

// Stands in for a completed run whose batch a later step blocked: a close must not reset it.
func TestCloseDay_CompletedRunWithBlockedBatch_NotReset(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	e.close(t)
	if err := e.wait(t); err != nil {
		t.Fatal(err)
	}
	run := e.runID(t)
	if _, err := e.db.Owner.Exec(t.Context(), `update settlement_batches set status = 'blocked' where business_date = $1`, e.date); err != nil {
		t.Fatal(err)
	}
	if got := e.close(t).GetStatus(); got != "blocked" {
		t.Fatalf("close replied %q, want the batch to stay blocked", got)
	}
	if got := e.runID(t); got != run {
		t.Fatalf("run ID %s, want %s", got, run)
	}
}

func TestDailyClose_UnknownCard_WaitsForResume(t *testing.T) {
	e := newEnv(t)
	recs := e.records(t)
	unknown, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	recs[1].PAN = unknown
	e.sim.Serve(e.date, pourtest.File(t, e.date, recs, nil))
	e.close(t)
	if b := e.waitStatus(t, "blocked"); b.GetBlockReason() != "unknown_card" {
		t.Fatalf("batch %v, want blocked by unknown_card", b)
	}
	run := e.runID(t)
	if got := e.close(t).GetStatus(); got != "blocked" {
		t.Fatalf("second close replied %q, want blocked", got)
	}
	if got := e.runID(t); got != run {
		t.Fatalf("run ID %s after the second close, want the waiting run %s", got, run)
	}

	account, ledgerID := uuid.NewString(), uuid.NewString()
	e.policy.AddCard(pan.Hash(e.secret, unknown), account, ledgerID)
	e.ledger.AddAccount(ledgerID, "customer:"+account)
	if _, err := e.resume(t); err != nil {
		t.Fatalf("ResumeDay: %v", err)
	}
	if err := e.wait(t); err != nil {
		t.Fatalf("run after the resume: %v", err)
	}
	if b := e.batch(t); b.GetStatus() != "settled" || b.GetBlockReason() != "" {
		t.Fatalf("batch %v, want settled", b)
	}
	if got := e.runID(t); got != run {
		t.Fatalf("run ID %s, want the resumed run %s", got, run)
	}
}

// resumeOnce is one ResumeDay; the result is the batch's date and status.
func (e *env) resumeOnce(t *testing.T) func() (string, error) {
	return func() (string, error) {
		b, err := e.resume(t)
		return b.GetBusinessDate() + " " + b.GetStatus(), err
	}
}

// adviceBlocked closes a day whose advice states the wrong net, and waits until the run blocks on it.
func (e *env) adviceBlocked(t *testing.T) {
	t.Helper()
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	e.sim.ServeAdvice(e.date, 5, settlementAddress)
	e.close(t)
	if b := e.waitStatus(t, "blocked"); b.GetBlockReason() != "advice_mismatch" || b.GetAdviceNetMinor() != 5 {
		t.Fatalf("batch %v, want blocked by advice_mismatch, advised 5", b)
	}
}

// requireStillBlockedOnce checks that resumes with the cause unfixed changed nothing and published nothing twice.
func (e *env) requireStillBlockedOnce(t *testing.T) {
	t.Helper()
	time.Sleep(2 * time.Second) // let the re-checks the resumes caused run
	if b := e.batch(t); b.GetStatus() != "blocked" || b.GetBlockReason() != "advice_mismatch" {
		t.Fatalf("batch %v, want still blocked by advice_mismatch", b)
	}
	if n := e.count(t, `select count(*) from settlement_batches`); n != 1 {
		t.Fatalf("%d batch rows, want 1", n)
	}
	if n := e.count(t, `select count(*) from outbox where event_type = 'settlement.blocked'`); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
	if n := e.count(t, `select count(*) from outbox where event_type = 'settlement.exception'`); n != 1 {
		t.Fatalf("%d settlement.exception events, want 1 advice_mismatch", n)
	}
	if n := e.treasury.Effects("settlement:" + e.date); n != 0 {
		t.Fatalf("%d settlement transfers, want 0", n)
	}
}

func TestResumeDay_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.adviceBlocked(t)
	idempotencytest.Duplicate(t, e.resumeOnce(t))
	e.requireStillBlockedOnce(t)
}

func TestResumeDay_Concurrent(t *testing.T) {
	e := newEnv(t)
	e.adviceBlocked(t)
	idempotencytest.Concurrent(t, 5, e.resumeOnce(t))
	e.requireStillBlockedOnce(t)
}

// Stands in for a run that completed with its batch blocked, before runs waited: nothing is left to signal.
func TestDailyClose_CompletedRun_ResumeDayIsFailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t), nil))
	e.close(t)
	if err := e.wait(t); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Owner.Exec(t.Context(), `update settlement_batches set status = 'blocked', block_reason = 'unknown_card' where business_date = $1`, e.date); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resume(t); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ResumeDay with no run waiting: %v, want FailedPrecondition, never Unavailable", err)
	}
}

// insertBatch writes a batch row directly, for the ResumeDay checks made before any signal.
func insertBatch(t *testing.T, db *pourtest.DB, date, status string, reason any) {
	t.Helper()
	if _, err := db.Owner.Exec(t.Context(), `insert into settlement_batches (business_date, status, block_reason, run_id, created_at, updated_at)
		values ($1, $2, $3, 'r', now(), now())`, date, status, reason); err != nil {
		t.Fatal(err)
	}
}

func TestResumeDay_NotBlocked_FailedPrecondition(t *testing.T) {
	db := pourtest.New(t)
	svc := service.New(db.AppPool(2), nil, "unused", clock.System(), nil)
	if _, err := svc.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: "2026-12-04"}); status.Code(err) != codes.NotFound {
		t.Fatalf("ResumeDay of a date never closed: %v, want NotFound", err)
	}
	insertBatch(t, db, "2026-12-05", "computed", nil)
	if _, err := svc.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: "2026-12-05"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ResumeDay of a computed batch: %v, want FailedPrecondition", err)
	}
}

func TestResumeDay_BadFile_FailedPrecondition(t *testing.T) {
	db := pourtest.New(t)
	svc := service.New(db.AppPool(2), nil, "unused", clock.System(), nil)
	insertBatch(t, db, "2026-12-05", "blocked", "bad_file")
	if _, err := svc.ResumeDay(t.Context(), &pourv1.ResumeDayRequest{BusinessDate: "2026-12-05"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ResumeDay of a bad_file block: %v, want FailedPrecondition", err)
	}
}

func TestGetBatch_Unknown_NotFound(t *testing.T) {
	svc := service.New(pourtest.New(t).AppPool(2), nil, "unused", clock.System(), nil)
	_, err := svc.GetBatch(t.Context(), &pourv1.GetBatchRequest{BusinessDate: "2026-12-05"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetBatch: %v, want NotFound", err)
	}
}

func TestResumeDay_StillUnverified_BlocksAgain(t *testing.T) {
	e := newEnv(t)
	e.treasury.AutoUnverify()
	// Two purchases and no refund net to 300, so the day pays.
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t)[:2], nil))
	e.sim.ServeAdvice(e.date, 300, settlementAddress)
	e.close(t)
	if b := e.waitStatus(t, "blocked"); b.GetBlockReason() != "transfer_unverified" {
		t.Fatalf("batch %v, want blocked by transfer_unverified", b)
	}
	for range 2 {
		if _, err := e.resume(t); err != nil {
			t.Fatalf("ResumeDay: %v", err)
		}
	}
	time.Sleep(2 * time.Second) // let the re-checks the resumes caused run
	if b := e.batch(t); b.GetStatus() != "blocked" || b.GetBlockReason() != "transfer_unverified" {
		t.Fatalf("batch %v, want still blocked by transfer_unverified", b)
	}
	if n := e.count(t, `select count(*) from outbox where event_type = 'settlement.blocked'`); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
	key := "settlement:" + e.date
	if n := e.treasury.Effects(key); n != 1 {
		t.Fatalf("%d settlement transfers, want 1: an unverified transfer is never sent again", n)
	}

	e.treasury.Confirm(key)
	if _, err := e.resume(t); err != nil {
		t.Fatalf("ResumeDay: %v", err)
	}
	if err := e.wait(t); err != nil {
		t.Fatalf("run after the transfer confirmed: %v", err)
	}
	if b := e.batch(t); b.GetStatus() != "settled" {
		t.Fatalf("batch %v, want settled", b)
	}
}

func TestListBatches_ReturnsTheRangeNewestFirstWithUpdatedAt(t *testing.T) {
	db := pourtest.New(t)
	svc := service.New(db.AppPool(2), nil, "unused", clock.System(), nil)
	for _, d := range []string{"2026-12-01", "2026-12-03", "2026-12-04", "2026-12-06"} {
		insertBatch(t, db, d, "blocked", "liquidity_shortfall")
	}
	res, err := svc.ListBatches(t.Context(), &pourv1.ListBatchesRequest{From: "2026-12-02", To: "2026-12-05"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range res.GetBatches() {
		got = append(got, b.GetBusinessDate())
		if b.GetUpdatedAt().AsTime().IsZero() || b.GetBlockReason() != "liquidity_shortfall" {
			t.Errorf("batch %s: updated_at %v, block_reason %q; want both filled", b.GetBusinessDate(), b.GetUpdatedAt(), b.GetBlockReason())
		}
	}
	if want := []string{"2026-12-04", "2026-12-03"}; !slices.Equal(got, want) {
		t.Fatalf("ListBatches(2026-12-02, 2026-12-05) = %v, want %v", got, want)
	}
}

// A batch's updated_at moves when the row changes, so an ops click made from an older page gets another key.
func TestGetBatch_UpdatedAtFollowsTheRow(t *testing.T) {
	db := pourtest.New(t)
	svc := service.New(db.AppPool(2), nil, "unused", clock.System(), nil)
	insertBatch(t, db, "2026-12-05", "blocked", "liquidity_shortfall")
	get := func() time.Time {
		res, err := svc.GetBatch(t.Context(), &pourv1.GetBatchRequest{BusinessDate: "2026-12-05"})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetBatch().GetUpdatedAt().AsTime()
	}
	before := get()
	if _, err := db.Owner.Exec(t.Context(), `update settlement_batches set updated_at = updated_at + interval '1 microsecond' where business_date = '2026-12-05'`); err != nil {
		t.Fatal(err)
	}
	if after := get(); !after.Equal(before.Add(time.Microsecond)) {
		t.Fatalf("updated_at %v after the row changed, want %v", after, before.Add(time.Microsecond))
	}
}

// insertRecord writes a clearing file for the date when none has the status yet, then one record in it, directly.
func insertRecord(t *testing.T, db *pourtest.DB, date, fileStatus, lifecycle, kind string, seq int) {
	t.Helper()
	var fileID string
	err := db.Owner.QueryRow(t.Context(), `insert into clearing_files (business_date, sha256, status, created_at, updated_at)
		values ($1::date, $1::text || $2::text, $2::text, now(), now())
		on conflict (business_date, sha256) do update set status = excluded.status returning id::text`, date, fileStatus).Scan(&fileID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Owner.Exec(t.Context(), `insert into clearing_records (file_id, seq, lifecycle_id, kind, pan_hmac, amount_minor, currency,
		interchange_minor, final, mcc, merchant, status, created_at, updated_at)
		values ($1, $2, $3, $4, '\x00', 100, 'USD', 0, true, '5814', 'Coffee', 'posted', now(), now())`, fileID, seq, lifecycle, kind); err != nil {
		t.Fatal(err)
	}
}

func TestPour_ListClearingRecords_FiltersByLifecycle(t *testing.T) {
	db := pourtest.New(t)
	svc := service.New(db.AppPool(2), nil, "unused", clock.System(), nil)
	insertRecord(t, db, "2026-12-04", "processed", "lc-a", "purchase", 1)
	insertRecord(t, db, "2026-12-04", "processed", "lc-b", "purchase", 2)
	insertRecord(t, db, "2026-12-05", "validated", "lc-a", "refund", 1)
	insertRecord(t, db, "2026-12-03", "rejected", "lc-a", "purchase", 1)

	list := func(date, lifecycle string) []string {
		t.Helper()
		res, err := svc.ListClearingRecords(t.Context(), &pourv1.ListClearingRecordsRequest{BusinessDate: date, LifecycleId: lifecycle})
		if err != nil {
			t.Fatalf("ListClearingRecords(%q, %q): %v", date, lifecycle, err)
		}
		var got []string
		for _, r := range res.GetRecords() {
			if r.GetFileId() == "" {
				t.Errorf("record %v has no file ID", r)
			}
			got = append(got, r.GetBusinessDate()+" "+r.GetLifecycleId()+" "+r.GetKind())
		}
		return got
	}
	for _, tc := range []struct {
		date, lifecycle string
		want            []string
	}{
		{"", "lc-a", []string{"2026-12-04 lc-a purchase", "2026-12-05 lc-a refund"}},
		{"2026-12-05", "lc-a", []string{"2026-12-05 lc-a refund"}},
		{"2026-12-04", "", []string{"2026-12-04 lc-a purchase", "2026-12-04 lc-b purchase"}},
		{"", "lc-none", nil},
		{"2026-12-03", "lc-a", nil},
	} {
		if got := list(tc.date, tc.lifecycle); !slices.Equal(got, tc.want) {
			t.Errorf("ListClearingRecords(%q, %q) = %v, want %v", tc.date, tc.lifecycle, got, tc.want)
		}
	}
}
