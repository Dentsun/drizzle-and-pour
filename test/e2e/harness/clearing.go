package harness

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

const (
	// settleWithin bounds one day close: pour retries a file network-sim has not cut without limit. It is longer than
	// drizzlectl's own bound because a test stack can be slow under load.
	settleWithin = 3 * time.Minute
	// retryBlockedFor is how long ReSettle asks again while a blocked batch may still belong to the failed run.
	retryBlockedFor = 10 * time.Second
)

// Day is one closed business day: what network-sim cut and what pour made of it.
type Day struct {
	closeday.Cut
	Batch *pourv1.Batch
}

// CloseDay closes the open business date as an operator does (drizzlectl close-day): network-sim cuts the file, pour
// closes that date, and the call returns once the batch is settled, receivable or blocked. A positive net is paid on
// chain first, so treasury needs the USDC (FundTreasury). Blocked is returned, not failed, so a test can assert it.
func (s *Stack) CloseDay(t testing.TB) Day {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), settleWithin)
	defer cancel()
	cut, err := closeday.CutDay(ctx, http.DefaultClient, s.NetworkSimURL, "")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := closeday.Settle(ctx, s.Pour, cut.BusinessDate, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("pour closing %s: %v", cut.BusinessDate, err)
	}
	t.Logf("closed %s: %d records, network-sim net %d, pour %s net %d", cut.BusinessDate, cut.RecordCount, cut.NetMinor, batch.GetStatus(), batch.GetNetMinor())
	return Day{Cut: cut, Batch: batch}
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
func Closed(b *pourv1.Batch) bool {
	return b.GetStatus() == "settled" || b.GetStatus() == "receivable"
}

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

// Increment sends an incremental 0100 (DE48 INC) for an approved lifecycle straight to card-auth and returns its
// response code. network-sim's control API cannot send one: it sends only a first authorization on a new lifecycle.
// The increment is on the lifecycle network-sim opened, so a capture against it is still queued through network-sim.
// shortcut: the 0100 goes straight to card-auth, not through network-sim; move it into network-sim when Shop3 or Allowance need incrementals (ADR 0067).
func (s *Stack) Increment(t testing.TB, lifecycleID string, c Card, amountMinor int64, merchantID, mcc string) string {
	t.Helper()
	var stanBytes [4]byte
	if _, err := rand.Read(stanBytes[:]); err != nil {
		t.Fatal(err)
	}
	// STANs of the simulator count up from 1; these start at 900000, so no (DE32, DE11, DE7) is shared.
	stan := fmt.Sprintf("%06d", 900000+binary.BigEndian.Uint32(stanBytes[:])%100000)
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0100")
	for de, v := range map[int]string{
		2: c.Number, 3: "000000", 4: fmt.Sprint(amountMinor), 7: time.Now().UTC().Format("0102150405"), 11: stan, 14: c.Expiry,
		18: mcc, 22: "071", 32: "100001", 37: fmt.Sprintf("%012s", stan), 41: "E2E00001", 42: merchantID, 43: "E2E harness",
		48: "INC", 49: "840", 62: lifecycleID,
	} {
		if err := msg.Field(de, v); err != nil {
			t.Fatalf("increment DE%d: cannot be set", de) // never the cause: DE2 is a card number
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := iso8583.Dial(ctx, cardAuthAddr, nil)
	if err != nil {
		t.Fatalf("increment: dial card-auth: %v", err)
	}
	defer func() { _ = cl.Close() }()
	reply, err := cl.Send(ctx, msg)
	if err != nil {
		t.Fatalf("increment: no reply: %v", err)
	}
	code, _ := reply.GetString(39)
	return code
}
