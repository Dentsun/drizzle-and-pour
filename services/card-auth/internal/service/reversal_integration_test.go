//go:build integration

package service

import (
	"net"
	"strings"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

// authorized sends an approved 0100 of amount for lifecycle n.
func (e *env) authorized(c *iso8583.Client, n int, amount int64) {
	e.t.Helper()
	if r := e.send(c, tap{lifecycle: lc(n), stan: stanOf(n), amount: amount}.msg()); code(r) != "00" {
		e.t.Fatalf("authorization %d: code %s", n, code(r))
	}
}

func TestReversal_Full_ReleasesAll(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	e.authorized(c, 1, 5000)

	reply := e.send(c, reversal(lc(1), stanOf(2), -1))

	if mti(reply) != "0410" || code(reply) != "00" {
		t.Fatalf("reply %s code %s, want 0410 00", mti(reply), code(reply))
	}
	rel := e.ledger.Releases()
	if len(rel) != 1 || rel[0].GetIdempotencyKey() != "rev:"+lc(1)+":"+stanOf(2) || rel[0].GetAmountMinor() != 0 || rel[0].GetIncrementKey() != "" {
		t.Fatalf("ledger releases: %v", rel)
	}
	if e.ledger.Held(lc(1)) != 0 || e.ledger.HoldStatus(lc(1)) != ledgerv1.HoldStatus_HOLD_STATUS_REVERSED || e.ledger.Funds() != 1_000_000 {
		t.Errorf("held %d, status %v, funds %d", e.ledger.Held(lc(1)), e.ledger.HoldStatus(lc(1)), e.ledger.Funds())
	}
	if row := e.row(revKey(stanOf(2))); row.Status != statusDone || row.Kind != kindReversal || row.AmountMinor != 5000 {
		t.Errorf("row: %+v", row)
	}
	events := e.outbox("card.reversed")
	if len(events) != 1 || events[0].AggregateID != "acct-1" || events[0].Traceparent == nil {
		t.Fatalf("card.reversed events: %+v", events)
	}
	var ev eventsv1.CardReversed
	events[0].into(t, &ev)
	if ev.GetReleasedMinor() != 5000 || ev.GetNewTotalMinor() != 0 || ev.GetLifecycleId() != lc(1) || ev.GetStan() != stanOf(2) || ev.GetLedgerAccountId() != "ledger-1" {
		t.Errorf("event: %v", &ev)
	}
	if len(e.policy.Releases()) != 0 {
		t.Errorf("a reversal called policy.Release; the hold.released event does that")
	}
}

func TestReversal_Partial_ReleasesDifference(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	e.authorized(c, 1, 5000)

	reply := e.send(c, reversal(lc(1), stanOf(2), 3000))

	if code(reply) != "00" {
		t.Fatalf("code %s, want 00", code(reply))
	}
	rel := e.ledger.Releases()
	if len(rel) != 1 || rel[0].GetAmountMinor() != 2000 {
		t.Fatalf("ledger releases: %v, want one of 2000", rel)
	}
	if e.ledger.Held(lc(1)) != 3000 || e.ledger.HoldStatus(lc(1)) != ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
		t.Errorf("held %d status %v, want 3000 active", e.ledger.Held(lc(1)), e.ledger.HoldStatus(lc(1)))
	}
	if row := e.row(revKey(stanOf(2))); row.AmountMinor != 2000 {
		t.Errorf("row released %d, want 2000", row.AmountMinor)
	}
	var ev eventsv1.CardReversed
	e.outbox("card.reversed")[0].into(t, &ev)
	if ev.GetReleasedMinor() != 2000 || ev.GetNewTotalMinor() != 3000 {
		t.Errorf("event: %v", &ev)
	}

	// A new total at or above what is held releases nothing and never reaches the ledger.
	if r := e.send(c, reversal(lc(1), stanOf(3), 3000)); code(r) != "00" {
		t.Errorf("no-op partial: code %s, want 00", code(r))
	}
	if r := e.send(c, reversal(lc(1), stanOf(4), 9000)); code(r) != "00" {
		t.Errorf("partial above the total: code %s, want 00", code(r))
	}
	if got := len(e.ledger.Releases()); got != 1 {
		t.Errorf("%d ledger releases, want the first only: a release of 0 or less means release all", got)
	}
	if e.ledger.Held(lc(1)) != 3000 {
		t.Errorf("held %d after the no-ops, want 3000", e.ledger.Held(lc(1)))
	}
}

func TestReversal_Twice_ReleasesOnce(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	e.authorized(c, 1, 5000)

	for range 2 {
		if r := e.send(c, reversal(lc(1), stanOf(2), -1)); code(r) != "00" {
			t.Fatalf("code %s, want 00", code(r))
		}
	}
	if got := len(e.ledger.Releases()); got != 1 {
		t.Errorf("%d ledger releases for a repeated reversal, want 1", got)
	}
	if got := len(e.outbox("card.reversed")); got != 1 {
		t.Errorf("%d events, want 1", got)
	}

	// A second reversal with its own trace number finds the hold ended; that is fine, and releases nothing more.
	if r := e.send(c, reversal(lc(1), stanOf(3), -1)); code(r) != "00" {
		t.Errorf("second full reversal: code %s, want 00", code(r))
	}
	if e.ledger.Funds() != 1_000_000 {
		t.Errorf("funds %d, want the hold released once", e.ledger.Funds())
	}
}

func TestReversal_ConcurrentPartials_EndAtLowestTotal(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	e.authorized(c, 1, 5000)
	// A slow ledger keeps each transaction open long enough for the others to read the total meanwhile.
	e.ledger.SetDelay(20*time.Millisecond, false)

	totals := []int64{4000, 3000, 2000, 1000}
	codes := make([]string, len(totals))
	done := make(chan int)
	for i, total := range totals {
		go func() {
			r, err := trySend(c, reversal(lc(1), stanOf(10+i), total), 10*time.Second)
			codes[i], _ = replyCodes(r, err)
			done <- i
		}()
	}
	for range totals {
		<-done
	}

	for i, got := range codes {
		if got != "00" {
			t.Errorf("reversal to %d: code %s", totals[i], got)
		}
	}
	if e.ledger.Held(lc(1)) != 1000 {
		t.Errorf("held %d, want 1000: the lowest new total", e.ledger.Held(lc(1)))
	}
	if e.ledger.Funds() != 1_000_000-1000 {
		t.Errorf("funds %d, want %d", e.ledger.Funds(), 1_000_000-1000)
	}
}

func TestReversal_Unknown_Replies00(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())

	reply := e.send(e.client(), reversal(lc(7), stanOf(1), -1))

	if mti(reply) != "0410" || code(reply) != "00" {
		t.Fatalf("reply %s code %s, want 0410 00", mti(reply), code(reply))
	}
	// The ledger is still asked, so it leaves a tombstone a late authorization will meet.
	if rel := e.ledger.Releases(); len(rel) != 1 || rel[0].GetAmountMinor() != 0 {
		t.Errorf("ledger releases: %v", rel)
	}
	if got := e.outbox(""); len(got) != 0 {
		t.Errorf("%d events for a lifecycle with no approved authorization, want none", len(got))
	}
	if row := e.row(revKey(stanOf(1))); row.Status != statusDone || row.AmountMinor != 0 {
		t.Errorf("row: %+v", row)
	}
}

func TestReversal_LedgerDown_NoReplyThenRetryWorks(t *testing.T) {
	opts := roomyOptions()
	opts.Deadline, opts.PolicyBudget, opts.LedgerBudget = 200*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	e := newEnv(t, 1_000_000, opts)
	c := e.client()
	e.authorized(c, 1, 5000)
	e.ledger.Fail("ReleaseHold", status.Error(codes.Unavailable, "down"))

	if _, err := trySend(c, reversal(lc(1), stanOf(2), -1), 400*time.Millisecond); err != iso8583.ErrTimeout {
		t.Fatalf("send error %v, want a timeout: a failed reversal sends no reply, never 91", err)
	}
	if row := e.row(revKey(stanOf(2))); row.Status != statusInFlight {
		t.Fatalf("row status %s, want in_flight", row.Status)
	}
	e.ledger.Fail("ReleaseHold", nil)

	// The retry waits out the stale claim (deadline plus grace), takes it over and runs the release.
	reply := e.send(c, reversal(lc(1), stanOf(2), -1))

	if code(reply) != "00" {
		t.Fatalf("retry code %s, want 00", code(reply))
	}
	if e.ledger.Held(lc(1)) != 0 || e.ledger.Funds() != 1_000_000 {
		t.Errorf("held %d funds %d after the retry", e.ledger.Held(lc(1)), e.ledger.Funds())
	}
	if row := e.row(revKey(stanOf(2))); row.Status != statusDone {
		t.Errorf("row: %+v", row)
	}
	if got := len(e.outbox("card.reversed")); got != 1 {
		t.Errorf("%d events, want 1", got)
	}
}

func TestReversal_Unparseable_Code30(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	// A 0400 whose DE90 is not digits packs fine with moov but fails the profile's Unpack.
	m := moov.NewMessage(iso8583.Spec())
	m.MTI("0400")
	for de, v := range map[int]string{7: txTime, 11: stanOf(1), 32: acquirer, 62: lc(1), 90: "X" + strings.Repeat("1", 41)} {
		if err := m.Field(de, v); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", e.srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := iso8583.WriteFrame(conn, packed); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, err := iso8583.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := iso8583.Unpack(raw)
	if err != nil {
		t.Fatal(err)
	}
	if mti(reply) != "0410" || code(reply) != "30" {
		t.Errorf("reply %s code %s, want 0410 30", mti(reply), code(reply))
	}
	if e.rowCount() != 0 || len(e.ledger.Releases()) != 0 {
		t.Errorf("an unparseable reversal left a row or reached the ledger")
	}
}

func TestReversal_MissingField_Code30_NoRow(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	c := e.client()
	for _, de := range []int{62, 90} {
		m := reversal(lc(1), stanOf(1), -1)
		m.UnsetField(de)
		if r := e.send(c, m); mti(r) != "0410" || code(r) != "30" {
			t.Errorf("without DE%d: reply %s code %s, want 0410 30", de, mti(r), code(r))
		}
	}
	if e.rowCount() != 0 || len(e.ledger.Releases()) != 0 {
		t.Errorf("a malformed reversal left a row or reached the ledger")
	}
}

func TestReversal_Duplicate_And_Concurrent_SameRequest(t *testing.T) {
	e := newEnv(t, 1_000_000, roomyOptions())
	e.authorized(e.client(), 1, 5000)
	e.ledger.SetDelay(20*time.Millisecond, false) // keeps the copies overlapping
	call := e.oneShot(func() *moov.Message { return reversal(lc(1), stanOf(2), 3000) })

	idempotencytest.Concurrent(t, 8, call)
	idempotencytest.Duplicate(t, call)

	if got := len(e.ledger.Releases()); got != 1 {
		t.Errorf("%d ledger releases for ten copies of one reversal, want 1", got)
	}
	if got := len(e.outbox("card.reversed")); got != 1 || e.ledger.Held(lc(1)) != 3000 {
		t.Errorf("%d events, held %d: the reversal took effect more than once", got, e.ledger.Held(lc(1)))
	}
}
