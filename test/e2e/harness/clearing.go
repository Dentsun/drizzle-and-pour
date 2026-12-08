package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/scenarios"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	// settleWithin bounds a close that ReSettle starts again, as the scenarios package bounds a day close: pour retries a
	// file network-sim has not cut without limit. It is longer than drizzlectl's close-day bound because a test stack
	// can be slow under load.
	settleWithin = 3 * time.Minute
	// retryBlockedFor is how long ReSettle asks again while a blocked batch may still belong to the failed run.
	retryBlockedFor = 10 * time.Second
)

// Day is one closed business day: what network-sim cut and what pour made of it.
type Day = scenarios.Day

// Scenarios is how the card scenarios of apps/drizzlectl/scenarios reach this stack.
func (s *Stack) Scenarios() scenarios.Stack {
	return scenarios.Stack{HTTP: http.DefaultClient, NetworkSimURL: s.NetworkSimURL, AccountsURL: s.AccountsURL, CardAuthAddr: cardAuthAddr,
		Pour: s.Pour, Clock: clock.System(), Poll: 100 * time.Millisecond}
}

// Play runs a card scenario of apps/drizzlectl/scenarios, the steps drizzlectl's scenario command runs, on the customer's
// funded card. It logs each day it closed and fails the test on the first wrong step.
func (s *Stack) Play(t testing.TB, sc scenarios.Scenario, cust Customer, c Card) scenarios.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute) // hold expiry closes eight days
	defer cancel()
	res, err := sc.Run(ctx, s.Scenarios(), scenarios.Account{ID: cust.AccountID, Bearer: cust.session}, scenarios.Card{Number: c.Number, Expiry: c.Expiry})
	for _, d := range res.Days {
		logDay(t, d)
	}
	if err != nil {
		t.Fatalf("%s: %v", sc.Name, err)
	}
	return res
}

func logDay(t testing.TB, d Day) {
	t.Helper()
	t.Logf("closed %s: %d records, network-sim net %d, pour %s net %d", d.BusinessDate, d.RecordCount, d.NetMinor, d.Batch.GetStatus(), d.Batch.GetNetMinor())
}

// CloseDay closes the open business date as an operator does (drizzlectl close-day): network-sim cuts the file, pour
// closes that date, and the call returns once the batch is settled, receivable or blocked. A positive net is paid on
// chain first, so treasury needs the USDC (FundTreasury). Blocked is returned, not failed, so a test can assert it.
func (s *Stack) CloseDay(t testing.TB) Day {
	t.Helper()
	d, err := s.Scenarios().CloseDay(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	logDay(t, d)
	return d
}

// CloseDays closes n days and fails unless each batch is Closed.
func (s *Stack) CloseDays(t testing.TB, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if d := s.CloseDay(t); !Closed(d.Batch) {
			t.Fatalf("day %d of %d (%s) is %s with net %d, want closed", i, n, d.BusinessDate, d.Batch.GetStatus(), d.Batch.GetNetMinor())
		}
	}
}

// Closed reports whether pour closed the day: settled (a positive net paid on chain and posted, or a zero net) or
// receivable (a negative net).
func Closed(b *pourv1.Batch) bool { return scenarios.Closed(b) }

// ReSettle has pour close a date again, as after a rejected file was corrected, and waits for the outcome.
//
// Pour writes the batch as blocked before Temporal closes the failed run, so for a moment CloseDay still returns the old
// run and its blocked batch, and a close made in that moment starts nothing. A blocked answer is therefore asked again
// for retryBlockedFor; only a close that starts a new run can come back closed.
func (s *Stack) ReSettle(t testing.TB, date string) *pourv1.Batch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), settleWithin)
	defer cancel()
	giveUp := time.Now().Add(retryBlockedFor)
	for {
		b, err := closeday.Settle(ctx, s.Pour, date, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("pour closing %s again: %v", date, err)
		}
		if b.GetStatus() != "blocked" || time.Now().After(giveUp) {
			return b
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Records lists the clearing records of the date's accepted file, in seq order.
func (s *Stack) Records(t testing.TB, date string) []*pourv1.ClearingRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := s.Pour.ListClearingRecords(ctx, &pourv1.ListClearingRecordsRequest{BusinessDate: date})
	if err != nil {
		t.Fatal(err)
	}
	return res.GetRecords()
}

// RecordFor finds the record of a lifecycle in the date's accepted file; it fails when there is none or more than one.
func (s *Stack) RecordFor(t testing.TB, date, lifecycleID string) *pourv1.ClearingRecord {
	t.Helper()
	var found []*pourv1.ClearingRecord
	for _, r := range s.Records(t, date) {
		if r.GetLifecycleId() == lifecycleID {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d clearing records for lifecycle %s on %s, want 1", len(found), lifecycleID, date)
	}
	return found[0]
}

// Queued is network-sim's reply to a queued clearing record.
type Queued struct {
	ID           string // capture_id, refund_id or force_post_id
	LifecycleID  string
	BusinessDate string
}

func (s *Stack) queue(t testing.TB, route, idField string, body any) Queued {
	t.Helper()
	var out map[string]string
	call(t, http.MethodPost, s.NetworkSimURL+route, "", body, http.StatusCreated, &out)
	return Queued{ID: out[idField], LifecycleID: out["lifecycle_id"], BusinessDate: out["business_date"]}
}

// Capture queues a purchase record for a lifecycle on the open business date. The control route is not capped at the
// authorized amount, so it clears a tip.
func (s *Stack) Capture(t testing.TB, lifecycleID string, amountMinor int64, final bool) Queued {
	t.Helper()
	return s.queue(t, "/v1/captures", "capture_id", map[string]any{"lifecycle_id": lifecycleID, "amount_minor": amountMinor, "final": final})
}

// Refund queues a refund of a captured lifecycle on the open business date.
func (s *Stack) Refund(t testing.TB, lifecycleID string, amountMinor int64) Queued {
	t.Helper()
	return s.queue(t, "/v1/refunds", "refund_id", map[string]any{"lifecycle_id": lifecycleID, "amount_minor": amountMinor})
}

// ForcePost queues a purchase for a card that nobody authorized.
func (s *Stack) ForcePost(t testing.TB, c Card, amountMinor int64, mcc, merchantID string) Queued {
	t.Helper()
	return s.queue(t, "/v1/force-posts", "force_post_id", map[string]any{
		"pan": c.Number, "expiry": c.Expiry, "amount_minor": amountMinor, "mcc": mcc, "merchant": merchantID,
	})
}

// SetFaults replaces network-sim's fault switches as a set: a switch left out is off. The values are booleans, except
// advice_offset_minor, which is cents.
func (s *Stack) SetFaults(t testing.TB, faults map[string]any) {
	t.Helper()
	call(t, http.MethodPut, s.NetworkSimURL+"/v1/faults", "", faults, http.StatusOK, nil)
}

// SetInterchange sets network-sim's interchange mode, "rules", "flat" or "off". It is process state in network-sim, so a
// test that sets it puts back "off", the mode every run starts in.
func (s *Stack) SetInterchange(t testing.TB, mode string) {
	t.Helper()
	call(t, http.MethodPut, s.NetworkSimURL+"/v1/interchange", "", map[string]string{"mode": mode}, http.StatusOK, nil)
}

// interchangeOff starts a run with interchange off, so each test's net is its amounts. network-sim's own default is the
// rule table, which the interchange tests set themselves.
func (s *Stack) interchangeOff(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.NetworkSimURL+"/v1/interchange", strings.NewReader(`{"mode":"off"}`))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("harness: network-sim interchange off: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("harness: network-sim interchange off: status %d", resp.StatusCode)
	}
	return nil
}

// FileRecord is one record line of a clearing file. A refund's InterchangeMinor is its take-back.
type FileRecord struct {
	Seq              int32  `json:"seq"`
	LifecycleID      string `json:"lifecycle_id"`
	Kind             string `json:"kind"`
	AmountMinor      int64  `json:"amount_minor"`
	InterchangeMinor int64  `json:"interchange_minor"`
}

// FileTrailer is the last line of a clearing file. Its InterchangeMinor is the purchases' interchange less the refunds'
// take-backs.
type FileTrailer struct {
	RecordCount      int   `json:"record_count"`
	PurchasesMinor   int64 `json:"purchases_minor"`
	RefundsMinor     int64 `json:"refunds_minor"`
	InterchangeMinor int64 `json:"interchange_minor"`
	NetMinor         int64 `json:"net_minor"`
}

// ClearingFile is a day's file as network-sim serves it.
type ClearingFile struct {
	Records []FileRecord
	Trailer FileTrailer
}

// ClearingFile fetches the file network-sim cut for a closed date, as pour does.
func (s *Stack) ClearingFile(t testing.TB, date string) ClearingFile {
	t.Helper()
	raw := callRaw(t, time.Minute, http.MethodGet, s.NetworkSimURL+"/v1/clearing-files/"+date, "", "", nil, http.StatusOK, nil)
	f, err := ParseClearingFile(raw)
	if err != nil {
		t.Fatalf("clearing file of %s: %v", date, err)
	}
	return f
}

// ParseClearingFile reads the JSON Lines file: a header, the records, a trailer.
func ParseClearingFile(raw []byte) (ClearingFile, error) {
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) < 2 {
		return ClearingFile{}, fmt.Errorf("%d lines, want a header and a trailer at least", len(lines))
	}
	var f ClearingFile
	for _, l := range lines[1 : len(lines)-1] {
		var r FileRecord
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			return ClearingFile{}, fmt.Errorf("record %q: %w", l, err)
		}
		f.Records = append(f.Records, r)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &f.Trailer); err != nil {
		return ClearingFile{}, fmt.Errorf("trailer: %w", err)
	}
	return f, nil
}

// SettlementAdviceNet is the net network-sim's advice for a closed date states.
func (s *Stack) SettlementAdviceNet(t testing.TB, date string) int64 {
	t.Helper()
	var advice struct {
		NetMinor int64 `json:"net_minor"`
	}
	call(t, http.MethodGet, s.NetworkSimURL+"/v1/settlement-advice/"+date, "", nil, http.StatusOK, &advice)
	return advice.NetMinor
}
