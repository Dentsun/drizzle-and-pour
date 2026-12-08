//go:build integration

package dayclose_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

func (e *env) expire(date string) error {
	_, err := e.acts.ExecuteActivity("ExpireHolds", date)
	return err
}

func (e *env) computeNet(ref dayclose.FileRef) error {
	_, err := e.acts.ExecuteActivity("ComputeNet", ref)
	return err
}

// closeDay runs the whole DailyClose workflow for date on Temporal's test environment with the real activities. The
// network's advice states net, treasury holds enough and confirms at once, and network-sim confirms the payment: the
// fake clock never reaches the confirm timeout, so without that the run would never end.
func (e *env) closeDay(t *testing.T, date string, net int64) error {
	t.Helper()
	e.sim.ServeAdvice(date, net, settlementAddress)
	e.sim.Settle(date, "0xsettled")
	e.treasury.SetBalance(1_000_000_00)
	e.treasury.AutoConfirm()
	var suite testsuite.WorkflowTestSuite
	wf := suite.NewTestWorkflowEnvironment()
	wf.RegisterActivity(e.a)
	wf.ExecuteWorkflow(dayclose.DailyClose, date)
	if !wf.IsWorkflowCompleted() {
		t.Fatalf("DailyClose(%s) did not complete", date)
	}
	return wf.GetWorkflowError()
}

func addDays(t *testing.T, date string, n int) string {
	t.Helper()
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		t.Fatal(err)
	}
	return d.AddDate(0, 0, n).Format("2006-01-02")
}

type totals struct {
	status                                         string
	purchases, refunds, interchange, net, recCount int64
}

func (e *env) totals(t *testing.T, date string) totals {
	t.Helper()
	var x totals
	err := e.db.Owner.QueryRow(context.Background(),
		`select status, purchases_minor, refunds_minor, interchange_minor, net_minor, record_count from settlement_batches where business_date = $1`, date).
		Scan(&x.status, &x.purchases, &x.refunds, &x.interchange, &x.net, &x.recCount)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func (e *env) processed(t *testing.T) []*eventsv1.ClearingFileProcessed {
	t.Helper()
	return outboxPayloads[eventsv1.ClearingFileProcessed](t, e, "clearing.file.processed")
}

// settled runs a good file through post and net: the records are registered with policy, accepted, posted.
func (e *env) settled(t *testing.T, date string, recs []pourtest.Record) dayclose.FileRef {
	t.Helper()
	e.cards(t, recs)
	ref := e.accept(t, date, recs)
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestExpireHolds_CutsOffAtTheEndOfTheBusinessDate(t *testing.T) {
	e := newEnv(t)
	if err := e.expire(day); err != nil {
		t.Fatal(err)
	}
	if got, want := e.ledger.ExpireCutOffs(), []time.Time{clock.EndOfDate(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))}; !slices.Equal(got, want) {
		t.Fatalf("as_of = %v, want %v (23:59:59.999999 UTC of the business date)", got, want)
	}
}

func TestDailyClose_ExpiresHoldsPastAsOf(t *testing.T) {
	e := newEnv(t)
	// card-auth sets expires_at to the end of the placing date plus seven days, so the hold survives the closes of
	// day to day+6 and expires at the close of day+7.
	placed := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	e.ledger.AddHold("L-hold", clock.EndOfDate(placed).Add(7*24*time.Hour))
	for n := range 8 {
		d := addDays(t, day, n)
		e.sim.Serve(d, pourtest.File(t, d, nil, nil))
		if err := e.closeDay(t, d, 0); err != nil {
			t.Fatalf("close %s: %v", d, err)
		}
		want := ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
		if n == 7 {
			want = ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED
		}
		if got := e.ledger.HoldStatus("L-hold"); got != want {
			t.Fatalf("after close %d (%s) the hold is %v, want %v", n+1, d, got, want)
		}
	}
}

func TestComputeNet_PurchasesMinusRefundsMinusInterchange(t *testing.T) {
	e := newEnv(t)
	recs := records(t) // purchases 450 and 1299, interchange 12 and 24, a refund of 100
	ref := e.settled(t, day, recs)
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	if got, want := e.totals(t, day), (totals{"computed", 1749, 100, 36, 1613, 3}); got != want {
		t.Fatalf("batch %+v, want %+v", got, want)
	}
	if got := e.fileStatus(t, ref); got != "processed" {
		t.Fatalf("file status %q, want processed", got)
	}
	ev := e.processed(t)
	if len(ev) != 1 {
		t.Fatalf("%d clearing.file.processed events, want 1", len(ev))
	}
	if g := ev[0]; g.GetBusinessDate() != day || g.GetFileId() != ref.FileID || g.GetRecordCount() != 3 || g.GetPurchasesMinor() != 1749 ||
		g.GetRefundsMinor() != 100 || g.GetInterchangeMinor() != 36 || g.GetNetMinor() != 1613 {
		t.Fatalf("event %v, want file %s with 3 records, 1749 purchases, 100 refunds, 36 interchange, net 1613", g, ref.FileID)
	}
}

func TestComputeNet_InterchangeOff(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	for i := range recs {
		recs[i].InterchangeMinor = 0
	}
	ref := e.settled(t, day, recs)
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	if got, want := e.totals(t, day), (totals{"computed", 1749, 100, 0, 1649, 3}); got != want {
		t.Fatalf("batch %+v, want %+v: the net is purchases less refunds", got, want)
	}
}

func TestComputeNet_SubtractsTakeBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		recs func([]pourtest.Record) []pourtest.Record
		want totals
	}{
		{"purchases and a refund", func(r []pourtest.Record) []pourtest.Record { return r }, totals{"computed", 1749, 100, 33, 1616, 3}},
		{"refund only", func(r []pourtest.Record) []pourtest.Record { return r[2:] }, totals{"computed", 0, 100, -3, -97, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			recs := records(t) // purchases 450 and 1299, interchange 12 and 24, a refund of 100
			recs[2].InterchangeMinor = 3
			ref := e.settled(t, day, tc.recs(recs))
			if err := e.computeNet(ref); err != nil {
				t.Fatal(err)
			}
			if got := e.totals(t, day); got != tc.want {
				t.Fatalf("batch %+v, want %+v", got, tc.want)
			}
			ev := e.processed(t)
			if len(ev) != 1 || ev[0].GetInterchangeMinor() != tc.want.interchange || ev[0].GetNetMinor() != tc.want.net {
				t.Fatalf("clearing.file.processed %v, want one with interchange %d and net %d", ev, tc.want.interchange, tc.want.net)
			}
		})
	}
}

func TestComputeNet_UnknownCard_KeepsBatchBlockedAndPublishesNothing(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.cards(t, []pourtest.Record{recs[0]})
	ref := e.accept(t, day, recs)
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	// A new run after a failed one resets the batch to running, and posting never blocks it again: the net step must.
	if _, err := e.db.Owner.Exec(context.Background(), `update settlement_batches set status = 'running' where business_date = $1`, day); err != nil {
		t.Fatal(err)
	}
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	if got := e.totals(t, day); got.status != "blocked" || got.net != 0 {
		t.Fatalf("batch %+v, want blocked with no net", got)
	}
	if got := e.fileStatus(t, ref); got != "validated" {
		t.Fatalf("file status %q, want validated: a blocked day is not processed", got)
	}
	if n := len(e.processed(t)); n != 0 {
		t.Fatalf("%d clearing.file.processed events for a blocked day, want 0", n)
	}
}

func TestComputeNet_RecordsStillPending_FailsAndChangesNothing(t *testing.T) {
	e := newEnv(t)
	ref := e.accept(t, day, records(t))
	if err := e.computeNet(ref); err == nil {
		t.Fatal("ComputeNet succeeded with pending records, want an error so the step retries")
	}
	if got := e.totals(t, day); got.status != "running" || got.net != 0 {
		t.Fatalf("batch %+v, want it left running", got)
	}
	if n := len(e.processed(t)); n != 0 {
		t.Fatalf("%d events, want 0", n)
	}
}

func TestComputeNet_AfterRunReset_FillsTheBatchAgain(t *testing.T) {
	e := newEnv(t)
	ref := e.settled(t, day, records(t))
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	// StartBatch of a new run clears the file and the count; the file is already validated, so ValidateFile does not set them again.
	if _, err := e.db.Owner.Exec(context.Background(),
		`update settlement_batches set status = 'running', file_id = null, record_count = 0 where business_date = $1`, day); err != nil {
		t.Fatal(err)
	}
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	if status, fileID, count := e.batch(t, day); status != "computed" || fileID != ref.FileID || count != 3 {
		t.Fatalf("batch %s, file %s, %d records; want computed, %s, 3", status, fileID, count, ref.FileID)
	}
	if got := len(e.processed(t)); got != 1 {
		t.Fatalf("%d clearing.file.processed events, want exactly 1 across both runs", got)
	}
}

func (e *env) netCall(acts func() error, date string) func() (string, error) {
	return func() (string, error) {
		if err := acts(); err != nil {
			return "", err
		}
		var net int64
		var status string
		err := e.db.Owner.QueryRow(context.Background(), `select status, net_minor from settlement_batches where business_date = $1`, date).Scan(&status, &net)
		return fmt.Sprintf("%s %d", status, net), err
	}
}

func TestComputeNet_Duplicate(t *testing.T) {
	e := newEnv(t)
	ref := e.settled(t, day, records(t))
	idempotencytest.Duplicate(t, e.netCall(func() error { return e.computeNet(ref) }, day))
	if n := len(e.processed(t)); n != 1 {
		t.Fatalf("%d clearing.file.processed events, want 1", n)
	}
}

func TestComputeNet_Concurrent(t *testing.T) {
	e := newEnv(t)
	ref := e.settled(t, day, records(t))
	idempotencytest.Concurrent(t, 4, e.netCall(func() error {
		_, err := newActs(e.a).ExecuteActivity("ComputeNet", ref)
		return err
	}, day))
	if n := len(e.processed(t)); n != 1 {
		t.Fatalf("%d clearing.file.processed events, want 1", n)
	}
	if got := e.totals(t, day); got.net != 1613 {
		t.Fatalf("net %d, want 1613", got.net)
	}
}

func TestExpireHolds_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.ledger.AddHold("L-hold", clock.EndOfDate(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)))
	idempotencytest.Duplicate(t, func() (string, error) {
		err := e.expire(day)
		return fmt.Sprint(e.ledger.HoldStatus("L-hold")), err
	})
}

func TestDailyClose_LateClearingAfterExpiry_PostsAndLinks(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	late := purchase(1, "L-late", number, 2000, true)
	e.cards(t, []pourtest.Record{late})
	placed := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	e.ledger.AddHold("L-late", clock.EndOfDate(placed).Add(7*24*time.Hour))
	for n := range 8 {
		d := addDays(t, day, n)
		e.sim.Serve(d, pourtest.File(t, d, nil, nil))
		if err := e.closeDay(t, d, 0); err != nil {
			t.Fatalf("close %s: %v", d, err)
		}
	}
	if got := e.ledger.HoldStatus("L-late"); got != ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED {
		t.Fatalf("hold is %v after the eighth close, want expired", got)
	}

	lateDay := addDays(t, day, 8)
	e.sim.Serve(lateDay, pourtest.File(t, lateDay, []pourtest.Record{late}, nil))
	if err := e.closeDay(t, lateDay, 2000); err != nil {
		t.Fatal(err)
	}
	ref := e.mustFetch(t, lateDay)
	k := key(ref, 1)
	if got, want := e.stored(t, ref), []string{"1 posted late " + e.ledger.TxID(k)}; !slices.Equal(got, want) || e.ledger.TxID(k) == "" {
		t.Fatalf("records %q, want %q: the late clearing posts and links to its ledger transaction", got, want)
	}
	ex := e.exceptions(t)
	if len(ex) != 1 || ex[0].GetType() != "late_clearing" || ex[0].GetBusinessDate() != lateDay {
		t.Fatalf("exceptions %v, want one late_clearing on %s", ex, lateDay)
	}
	if got, want := e.totals(t, lateDay), (totals{"settled", 2000, 0, 0, 2000, 1}); got != want {
		t.Fatalf("batch %+v, want %+v: the late clearing is part of its day's net", got, want)
	}
}
