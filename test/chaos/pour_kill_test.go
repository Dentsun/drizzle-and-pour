//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/crashpoint"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The file is all or nothing before anything posts, and each record is its own step, so a restart resumes instead of
// doubling. pour dies halfway through a clearing file of purchases and refunds, after the ledger committed a record and
// before pour marked it posted. Temporal retries the posting on the restarted pour, which posts that record again under
// its clr:<file_id>:<seq> key and gets the stored transaction (INV-5): every record posts once, the customer's balance
// moved by each purchase and refund exactly once, the net is the file's trailer and the advice, the trial balance is zero,
// the ledger's invariant check passes and recon finds nothing.
func TestChaos_PourKilledMidClearingFile_EachRecordPostsOnce(t *testing.T) {
	s, marker := startCrashing(t, "DRIZZLE_POUR", "mid_clearing_file")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	err := s.FundTreasury(ctx, floatCents)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	// Interchange gives the purchases a share, and a refund its take-back once network-sim computes one, so the net is
	// not just amounts.
	s.SetInterchange(t, "flat")
	t.Cleanup(func() { s.SetInterchange(t, "off") })

	cust := s.NewCustomer(t)
	card := s.IssueCard(t, cust)
	s.ProbeUntil(t, card, probeMinor, coffeeShop, "51")
	s.Fund(t, cust, fundedMinor)
	purchases := []int64{1200, 845, 2345, 610}
	var lifecycles []string
	for _, amount := range purchases {
		tap := s.Authorize(t, card, amount, coffeeShop)
		if tap.ResponseCode != "00" {
			t.Fatalf("tap of %d answered %q, want 00", amount, tap.ResponseCode)
		}
		s.Capture(t, tap.LifecycleID, amount, true)
		lifecycles = append(lifecycles, tap.LifecycleID)
	}
	refunds := map[string]int64{lifecycles[0]: 1200, lifecycles[2]: 1000} // one in full, one in part
	for lc, amount := range refunds {
		s.Refund(t, lc, amount)
	}

	ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
	cut, err := closeday.CutDay(ctx, http.DefaultClient, s.NetworkSimURL, "")
	if err == nil {
		_, err = s.Pour.CloseDay(ctx, &pourv1.CloseDayRequest{BusinessDate: cut.BusinessDate})
	}
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	date := cut.BusinessDate
	if want := len(purchases) + len(refunds); cut.RecordCount != want {
		t.Fatalf("network-sim cut %d records, want %d", cut.RecordCount, want)
	}

	code, err := s.WaitExited("pour", 4*time.Minute)
	if err != nil || code != crashpoint.ExitCode {
		t.Fatalf("pour: exit %d, %v; want the crash point's exit %d", code, err, crashpoint.ExitCode)
	}
	fired, err := os.ReadFile(marker) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatalf("crash marker: %v", err)
	}
	crashedKey := strings.TrimSpace(string(fired))
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
	err = s.Restart(ctx, "pour")
	cancel()
	if err != nil {
		t.Fatal(err)
	}

	// With no count set, the crash point waits for half the pending records, in seq order.
	records := s.Records(t, date)
	if len(records) != cut.RecordCount {
		t.Fatalf("pour holds %d records, want the file's %d", len(records), cut.RecordCount)
	}
	crashed := records[cut.RecordCount/2-1]
	crashedSeq := crashed.GetSeq()
	if crashedKey != fmt.Sprintf("clr:%s:%d", crashed.GetFileId(), crashedSeq) {
		t.Fatalf("pour crashed on %q, want the key of record %d, half of the file's %d", crashedKey, crashedSeq, cut.RecordCount)
	}
	// Temporal retries the posting only once its attempt times out, so the restarted pour may not have resumed yet.
	for _, r := range records {
		if r.GetSeq() < crashedSeq && r.GetStatus() != "posted" || r.GetSeq() >= crashedSeq && r.GetStatus() != "pending" && r.GetStatus() != "posted" {
			t.Errorf("after the restart record %d is %s, want posted before the crashed record %d and pending or posted from it", r.GetSeq(), r.GetStatus(), crashedSeq)
		}
	}

	// The operator closes the date again, as after any crash: pour answers with the resumed run, never a second file.
	ctx, cancel = context.WithTimeout(context.Background(), settleAfter)
	batch, err := closeday.Settle(ctx, s.Pour, date, 100*time.Millisecond)
	cancel()
	if err != nil {
		t.Fatalf("pour closing %s again after the restart: %v", date, err)
	}
	if !harness.Closed(batch) {
		t.Fatalf("%s is %s (%s) after the restart, want closed", date, batch.GetStatus(), batch.GetBlockReason())
	}
	records = s.Records(t, date)
	if int(batch.GetRecordCount()) != cut.RecordCount || len(records) != cut.RecordCount || batch.GetFileId() != crashed.GetFileId() {
		t.Fatalf("the batch counts %d records of file %s and pour lists %d, want the file %s of %d records",
			batch.GetRecordCount(), batch.GetFileId(), len(records), crashed.GetFileId(), cut.RecordCount)
	}
	txIDs := map[string]int32{}
	var net int64
	for _, r := range records {
		if r.GetFileId() != crashed.GetFileId() {
			t.Errorf("record %d is in file %s, want the crashed file %s", r.GetSeq(), r.GetFileId(), crashed.GetFileId())
		}
		if r.GetStatus() != "posted" || r.GetLedgerTransactionId() == "" {
			t.Errorf("record %d is %s with ledger transaction %q, want posted", r.GetSeq(), r.GetStatus(), r.GetLedgerTransactionId())
		}
		if seq, seen := txIDs[r.GetLedgerTransactionId()]; seen {
			t.Errorf("records %d and %d name the same ledger transaction %s", seq, r.GetSeq(), r.GetLedgerTransactionId())
		}
		txIDs[r.GetLedgerTransactionId()] = r.GetSeq()
		// A refund's interchange is its take-back, so it adds back what its purchase gave up.
		if r.GetKind() == "refund" {
			net += r.GetInterchangeMinor() - r.GetAmountMinor()
		} else {
			net += r.GetAmountMinor() - r.GetInterchangeMinor()
		}
	}
	if batch.GetNetMinor() != cut.NetMinor || batch.GetNetMinor() != net || s.SettlementAdviceNet(t, date) != net {
		t.Errorf("pour's net %d, the file's trailer %d, the advice %d, want all equal to the records' %d",
			batch.GetNetMinor(), cut.NetMinor, s.SettlementAdviceNet(t, date), net)
	}

	var spent int64
	for _, amount := range purchases {
		spent += amount
	}
	for _, amount := range refunds {
		spent -= amount
	}
	if b := s.Balance(t, cust); b.Posted != fundedMinor-spent || b.Held != 0 {
		t.Errorf("customer posted %d held %d, want %d held 0: each purchase and refund once", b.Posted, b.Held, fundedMinor-spent)
	}
	harness.Eventually(t, "network-sim confirms "+date+" was paid", 3*time.Minute, func() bool { return s.NetworkSettlement(t, date).Settled })
	if run := s.Reconcile(t, date); run.GetExceptionsOpened() != 0 || len(run.GetPending()) != 0 {
		t.Errorf("recon opened %d exceptions with %d items in flight, want none", run.GetExceptionsOpened(), len(run.GetPending()))
	}
	for _, e := range s.Exceptions(t, date) {
		t.Errorf("exception on %s: %s %s %q %s", date, e.GetType(), e.GetStatus(), e.GetRef(), e.GetDetail())
	}
	checkBooks(t, s)
}
