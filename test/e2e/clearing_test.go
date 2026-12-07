//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The clearing scenarios share one stack and one business date, which every close moves on by a day. Each test funds
// its own customer and reads only that customer's balance, holds and records, so none depends on the order of the others.
// A hold placed on business date D with the seven-day life survives the closes of D to D+6 and expires at the close of
// D+7, the eighth (ADR 0063, ADR 0066).

// tapped authorizes amountMinor at the coffee shop and fails unless it is approved.
func tapped(t *testing.T, c harness.Card, amountMinor int64) harness.Outcome {
	t.Helper()
	tap := stack.Authorize(t, c, amountMinor, coffeeShop)
	if tap.ResponseCode != "00" {
		t.Fatalf("tap of %d answered %q, want 00", amountMinor, tap.ResponseCode)
	}
	return tap
}

// closedDay closes the open day and fails unless pour computed its net.
func closedDay(t *testing.T) harness.Day {
	t.Helper()
	d := stack.CloseDay(t)
	if !harness.Closed(d.Batch) {
		t.Fatalf("%s is %s with net %d, want closed", d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetNetMinor())
	}
	return d
}

// wantRecord checks one posted clearing record of a lifecycle.
func wantRecord(t *testing.T, d harness.Day, lifecycleID, kind string, amountMinor int64, matchKind string) *pourv1.ClearingRecord {
	t.Helper()
	r := stack.RecordFor(t, d.BusinessDate, lifecycleID)
	if r.GetStatus() != "posted" || r.GetKind() != kind || r.GetAmountMinor() != amountMinor || r.GetMatchKind() != matchKind || r.GetLedgerTransactionId() == "" {
		t.Errorf("record %+v, want a posted %s of %d matched as %q with its ledger transaction", r, kind, amountMinor, matchKind)
	}
	return r
}

func wantNoHolds(t *testing.T, cust harness.Customer) {
	t.Helper()
	if holds := stack.Holds(t, cust); len(holds) != 0 {
		t.Errorf("holds %+v, want none", holds)
	}
}

// Tip: $4.50 authorized and $5.40 cleared posts $5.40 and ends the hold. The tap is approved and the record is posted,
// so nothing is declined.
func TestScenario_Tip(t *testing.T) {
	cust, c := funded(t, 10000)
	tap := tapped(t, c, 450)
	wantBalance(t, cust, 10000, 450)
	stack.Capture(t, tap.LifecycleID, 540, true)

	d := closedDay(t)
	wantRecord(t, d, tap.LifecycleID, "purchase", 540, "matched")
	wantBalance(t, cust, 9460, 0)
	wantNoHolds(t, cust)
}

// Incremental: $100.00 plus a $50.00 increment is one hold of $150.00; clearing $142.00 posts $142.00 and releases the hold.
func TestScenario_Incremental(t *testing.T) {
	cust, c := funded(t, 20000)
	base := tapped(t, c, 10000)
	if code := stack.Increment(t, base.LifecycleID, c, 5000, coffeeShop, "5814"); code != "00" {
		t.Fatalf("increment answered %q, want 00", code)
	}
	wantBalance(t, cust, 20000, 15000)
	if holds := stack.Holds(t, cust); len(holds) != 1 || holds[0].HeldMinor != 15000 || holds[0].LifecycleID != base.LifecycleID {
		t.Fatalf("holds %+v, want one of $150.00 on lifecycle %s", holds, base.LifecycleID)
	}
	stack.Capture(t, base.LifecycleID, 14200, true)

	d := closedDay(t)
	wantRecord(t, d, base.LifecycleID, "purchase", 14200, "matched")
	wantBalance(t, cust, 5800, 0)
	wantNoHolds(t, cust)
}

// splitShipment clears $60.00 in two shipments on two days: $25.00 not final leaves $35.00 held, $35.00 final leaves none.
func splitShipment(t *testing.T) {
	t.Helper()
	cust, c := funded(t, 10000)
	tap := tapped(t, c, 6000)
	stack.Capture(t, tap.LifecycleID, 2500, false)

	d1 := closedDay(t)
	wantRecord(t, d1, tap.LifecycleID, "purchase", 2500, "matched")
	wantBalance(t, cust, 7500, 3500)
	if holds := stack.Holds(t, cust); len(holds) != 1 || holds[0].HeldMinor != 3500 {
		t.Errorf("holds %+v after the first shipment, want one of $35.00", holds)
	}

	stack.Capture(t, tap.LifecycleID, 3500, true)
	d2 := closedDay(t)
	wantRecord(t, d2, tap.LifecycleID, "purchase", 3500, "matched")
	wantBalance(t, cust, 4000, 0)
	wantNoHolds(t, cust)
}

func TestScenario_SplitShipment(t *testing.T) { splitShipment(t) }

// Force post: a clearing record for a card nobody authorized posts $12.00 and raises a force_post exception.
func TestScenario_ForcePost(t *testing.T) {
	cust, c := funded(t, 10000)
	events := exceptionsFrom(t)
	fp := stack.ForcePost(t, c, 1200, "5814", coffeeShop)

	d := closedDay(t)
	wantRecord(t, d, fp.LifecycleID, "purchase", 1200, "force_post")
	wantBalance(t, cust, 8800, 0)
	if ev := events.await(t, "force_post", fp.LifecycleID); ev.GetBusinessDate() != d.BusinessDate {
		t.Errorf("force_post exception for %s, want the closed date %s", ev.GetBusinessDate(), d.BusinessDate)
	}
}

// Hold expiry: a $20.00 hold survives seven closes and expires at the eighth, and the funds are available again.
func TestScenario_HoldExpiry(t *testing.T) {
	cust, c := funded(t, 10000)
	tapped(t, c, 2000)
	wantBalance(t, cust, 10000, 2000)

	stack.CloseDays(t, 7)
	wantBalance(t, cust, 10000, 2000)
	if holds := stack.Holds(t, cust); len(holds) != 1 {
		t.Fatalf("holds %+v after seven closes, want the hold still there", holds)
	}

	stack.CloseDays(t, 1)
	wantBalance(t, cust, 10000, 0)
	wantNoHolds(t, cust)
}

// Refund: a $5.40 refund of a cleared purchase credits the customer $5.40 and takes $5.40 off the day's net.
func TestScenario_Refund(t *testing.T) {
	cust, c := funded(t, 10000)
	tap := tapped(t, c, 540)
	stack.Capture(t, tap.LifecycleID, 540, true)
	bought := closedDay(t)
	wantBalance(t, cust, 9460, 0)
	if bought.Batch.GetNetMinor() != 540 || bought.NetMinor != 540 {
		t.Errorf("the purchase day's net is pour %d, network-sim %d, want 540", bought.Batch.GetNetMinor(), bought.NetMinor)
	}

	stack.Refund(t, tap.LifecycleID, 540)
	refunded := closedDay(t)
	refund := stack.RecordFor(t, refunded.BusinessDate, tap.LifecycleID)
	if refund.GetKind() != "refund" || refund.GetStatus() != "posted" || refund.GetAmountMinor() != 540 || refund.GetLedgerTransactionId() == "" {
		t.Errorf("refund record %+v, want a posted refund of 540", refund)
	}
	wantBalance(t, cust, 10000, 0)
	if refunded.Batch.GetNetMinor() != -540 || refunded.NetMinor != -540 {
		t.Errorf("the refund day's net is pour %d, network-sim %d, want -540: 540 lower than a day without it", refunded.Batch.GetNetMinor(), refunded.NetMinor)
	}
}

// Bad control total: a file whose trailer total is wrong is rejected before anything posts; once the network serves the
// right file for the same date, the same date closes.
func TestScenario_BadControlTotal(t *testing.T) {
	cust, c := funded(t, 10000)
	tap := tapped(t, c, 450)
	stack.Capture(t, tap.LifecycleID, 450, true)
	stack.SetFaults(t, map[string]bool{"bad_control_total": true})
	t.Cleanup(func() { stack.SetFaults(t, map[string]bool{}) })

	d := stack.CloseDay(t)
	if d.Batch.GetStatus() != "blocked" {
		t.Fatalf("%s is %s, want blocked", d.BusinessDate, d.Batch.GetStatus())
	}
	if recs := stack.Records(t, d.BusinessDate); len(recs) != 0 {
		t.Errorf("%d records stored from a rejected file, want none", len(recs))
	}
	wantBalance(t, cust, 10000, 450)

	stack.SetFaults(t, map[string]bool{})
	if b := stack.ReSettle(t, d.BusinessDate); !harness.Closed(b) {
		t.Fatalf("the corrected file for %s is %s with net %d, want closed", d.BusinessDate, b.GetStatus(), b.GetNetMinor())
	}
	wantRecord(t, d, tap.LifecycleID, "purchase", 450, "matched")
	wantBalance(t, cust, 9550, 0)
}

// Interchange on: the flat rate takes $0.13 of a $5.40 purchase, and pour's net equals the network's advice.
func TestScenario_InterchangeOn(t *testing.T) {
	stack.SetInterchange(t, "flat")
	t.Cleanup(func() { stack.SetInterchange(t, "off") })
	cust, c := funded(t, 10000)
	tap := tapped(t, c, 540)
	stack.Capture(t, tap.LifecycleID, 540, true)

	d := closedDay(t)
	if r := wantRecord(t, d, tap.LifecycleID, "purchase", 540, "matched"); r.GetInterchangeMinor() != 13 {
		t.Errorf("interchange %d, want 13", r.GetInterchangeMinor())
	}
	if got, advice := d.Batch.GetNetMinor(), stack.SettlementAdviceNet(t, d.BusinessDate); got != 527 || got != advice || got != d.NetMinor {
		t.Errorf("net: pour %d, advice %d, close reply %d, want 527 in all three", got, advice, d.NetMinor)
	}
	wantBalance(t, cust, 9460, 0)
}

// The split shipment again after the business date has moved on a week: the scenarios do not depend on running first.
func TestScenario_SplitShipment_AfterSevenDayAdvance(t *testing.T) {
	stack.CloseDays(t, 7)
	splitShipment(t)
}

// Everything above is double entry: the ledger's trial balance is still zero (INV-2).
func TestScenario_Clearing_TrialBalanceStaysBalanced(t *testing.T) {
	if tb := stack.TrialBalance(t); !tb.Balanced {
		t.Errorf("trial balance %+v after the clearing scenarios, want balanced", tb)
	}
}

// exceptions reads clearing.exception events from pour's topic.
type exceptions struct{ c *kafka.Consumer }

// exceptionsFrom starts a new consumer group, which reads the clearing topic from the start.
func exceptionsFrom(t *testing.T) exceptions {
	t.Helper()
	c, err := kafka.NewConsumer(stack.KafkaBrokers, "e2e-clearing-"+uuid.NewString(), "drizzle.clearing.v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return exceptions{c}
}

// await waits for the exception of a type on a lifecycle. Debezium delivers it after the close returned.
func (e exceptions) await(t *testing.T, typ, lifecycleID string) *eventsv1.ClearingException {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for {
		recs, err := e.c.Poll(ctx)
		for _, r := range recs {
			var env eventsv1.Envelope
			var ev eventsv1.ClearingException
			if proto.Unmarshal(r.Value, &env) == nil && env.GetType() == "clearing.exception" && env.GetPayload().UnmarshalTo(&ev) == nil &&
				ev.GetType() == typ && ev.GetLifecycleId() == lifecycleID {
				return &ev
			}
		}
		if err != nil {
			t.Fatalf("no %s exception for lifecycle %s on drizzle.clearing.v1 (%v): check make connectors", typ, lifecycleID, err)
		}
	}
}
