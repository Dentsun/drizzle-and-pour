//go:build integration

package service_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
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
	db     *pourtest.DB
	sim    *pourtest.NetworkSim
	tc     client.Client
	svc    *service.Service
	date   string
	secret []byte
	ledger *pourtest.FakeLedger
	policy *pourtest.FakePolicy
}

// newEnv starts a worker with the real activities on its own task queue, against the Compose Temporal. The date is
// random in 2200-2299 because Temporal keeps workflow IDs across test runs and the ID is fixed by the date.
func newEnv(t *testing.T) *env {
	t.Helper()
	tc := pourtest.Temporal(t)
	e := &env{db: pourtest.New(t), sim: pourtest.StartNetworkSim(t), tc: tc,
		date:   time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.IntN(36500)).Format("2006-01-02"), //nolint:gosec // G404: spreads test dates, not a secret
		secret: pourtest.HMACSecret(t), ledger: pourtest.NewFakeLedger(), policy: pourtest.NewFakePolicy()}
	pool := e.db.AppPool(2)
	clk := clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC))
	queue := "pour-test-" + uuid.NewString()
	w := worker.New(tc, queue, worker.Options{})
	w.RegisterWorkflow(dayclose.DailyClose)
	w.RegisterActivity(&dayclose.Activities{
		Pool: pool, HTTP: &http.Client{Timeout: 10 * time.Second}, NetworkSimURL: e.sim.URL, PANKey: e.secret, Clock: clk,
		Ledger: e.ledger, Policy: e.policy,
	})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	e.svc = service.New(pool, tc, queue, clk)
	return e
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
	if first.GetStatus() != "computed" {
		t.Fatalf("batch %q after the run, want computed", first.GetStatus())
	}
	again := e.close(t)
	if again.GetStatus() != "computed" {
		t.Fatalf("second close replied %q, want the computed batch as it is", again.GetStatus())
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
	if err := e.db.Owner.QueryRow(t.Context(), `select id::text from clearing_files where status = 'validated'`).Scan(&validated); err != nil {
		t.Fatal(err)
	}
	if got := e.batch(t).GetFileId(); got != validated {
		t.Fatalf("batch file %q, want the validated file %q", got, validated)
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

func TestDailyClose_UnknownCard_CompletesWithBatchBlocked(t *testing.T) {
	e := newEnv(t)
	recs := e.records(t)
	unknown, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	recs[1].PAN = unknown
	e.sim.Serve(e.date, pourtest.File(t, e.date, recs, nil))
	e.close(t)
	if err := e.wait(t); err != nil {
		t.Fatalf("run: %v, want success: an unknown card never fails the run", err)
	}
	run := e.runID(t)
	if got := e.batch(t).GetStatus(); got != "blocked" {
		t.Fatalf("batch %q, want blocked", got)
	}
	if got := e.close(t).GetStatus(); got != "blocked" {
		t.Fatalf("second close replied %q, want blocked", got)
	}
	if got := e.runID(t); got != run {
		t.Fatalf("run ID %s after the second close, want %s", got, run)
	}
}

func TestGetBatch_Unknown_NotFound(t *testing.T) {
	svc := service.New(pourtest.New(t).AppPool(2), nil, "unused", clock.System())
	_, err := svc.GetBatch(t.Context(), &pourv1.GetBatchRequest{BusinessDate: "2026-12-05"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetBatch: %v, want NotFound", err)
	}
}
