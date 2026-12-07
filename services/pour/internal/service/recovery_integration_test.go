//go:build integration

package service_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

const retryNote = "the transfer reverted; treasury holds the net again"

func (e *env) first() string { return "settlement:" + e.date }

// paying closes a day whose two purchases net to 300 cents, with the first settlement intent starting as firstStatus,
// and waits until the batch has wantStatus and wantReason.
func (e *env) paying(t *testing.T, firstStatus, wantStatus, wantReason string) {
	t.Helper()
	e.treasury.StartAs(e.first(), firstStatus)
	e.sim.Serve(e.date, pourtest.File(t, e.date, e.records(t)[:2], nil)) // two purchases, no refund: the day pays
	e.sim.ServeAdvice(e.date, 300, settlementAddress)
	e.close(t)
	if b := e.waitStatus(t, wantStatus); b.GetBlockReason() != wantReason {
		t.Fatalf("batch %v, want %s with reason %q", b, wantStatus, wantReason)
	}
}

func (e *env) retry(t *testing.T, n string) (*pourv1.Batch, error) {
	t.Helper()
	r, err := e.svc.RetrySettlement(t.Context(), &pourv1.RetrySettlementRequest{
		BusinessDate: e.date, Note: retryNote, IdempotencyKey: "retry:" + e.date + ":" + n,
	})
	return r.GetBatch(), err
}

// retryOnce is one RetrySettlement of :2; the result is the batch's intent key, because its status moves as the run
// goes on.
func (e *env) retryOnce(t *testing.T) func() (string, error) {
	return func() (string, error) {
		b, err := e.retry(t, "2")
		return b.GetTransferIntentKey(), err
	}
}

func (e *env) resolve(t *testing.T) (*pourv1.ResolveUnverifiedResponse, error) {
	t.Helper()
	const note = "no receipt on the explorer; spend the nonce"
	sum := sha256.Sum256([]byte(note))
	return e.svc.ResolveUnverified(t.Context(), &pourv1.ResolveUnverifiedRequest{
		BusinessDate: e.date, Note: note, IdempotencyKey: "resolve-unverified:" + e.date + ":" + hex.EncodeToString(sum[:]),
	})
}

func (e *env) resolveOnce(t *testing.T) func() (string, error) {
	return func() (string, error) {
		r, err := e.resolve(t)
		return r.GetTransferStatus() + "|" + r.GetCancelIntentKey() + "|" + r.GetBatch().GetBlockReason(), err
	}
}

// confirmedKeys is the transfer_intent_key of every settlement.confirmed in pour's outbox.
func (e *env) confirmedKeys(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.Owner.Query(t.Context(), `select payload from outbox where event_type = 'settlement.confirmed'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var env eventsv1.Envelope
		if err := proto.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		var c eventsv1.SettlementConfirmed
		if err := anypb.UnmarshalTo(env.GetPayload(), &c, proto.UnmarshalOptions{}); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, c.GetTransferIntentKey())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

// requireSettledByRetry checks a day paid by its :2 intent: settled with that key and its hash, one settlement.confirmed
// carrying it, one ledger posting under stl:<date>, and every send of :2 with the first attempt's address and amount.
func (e *env) requireSettledByRetry(t *testing.T) {
	t.Helper()
	if err := e.wait(t); err != nil {
		t.Fatalf("run after the retry: %v", err)
	}
	retry := e.first() + ":2"
	b := e.batch(t)
	if b.GetStatus() != "settled" || b.GetTransferIntentKey() != retry || b.GetTxHash() == "" {
		t.Fatalf("batch %v, want settled by %s with its hash", b, retry)
	}
	if keys := e.confirmedKeys(t); len(keys) != 1 || keys[0] != retry {
		t.Fatalf("settlement.confirmed keys %v, want one carrying %s", keys, retry)
	}
	if n := e.ledger.Effects("stl:" + e.date); n != 1 {
		t.Fatalf("%d postings under stl:%s, want 1", n, e.date)
	}
	var sends int
	for _, c := range e.treasury.Calls() {
		if c.GetIntentKey() != retry {
			continue
		}
		sends++
		if c.GetToAddress() != settlementAddress || c.GetAmountMinor() != 300 {
			t.Fatalf("SendSettlement %v, want the first attempt's 300 cents to %s", c, settlementAddress)
		}
	}
	if sends == 0 || e.treasury.Effects(retry) != 1 {
		t.Fatalf("%d sends and %d stored transfers for %s, want at least 1 and exactly 1", sends, e.treasury.Effects(retry), retry)
	}
}

func TestRetrySettlement_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "failed", "blocked", "transfer_failed")
	idempotencytest.Duplicate(t, e.retryOnce(t))
	e.requireOneRetry(t)
}

func TestRetrySettlement_Concurrent(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "failed", "blocked", "transfer_failed")
	idempotencytest.Concurrent(t, 5, e.retryOnce(t))
	e.requireOneRetry(t)
}

func (e *env) requireOneRetry(t *testing.T) {
	t.Helper()
	e.requireSettledByRetry(t)
	if n := e.treasury.Effects(e.first() + ":3"); n != 0 {
		t.Fatalf("%d transfers under :3, want 0", n)
	}
}

func TestRetrySettlement_AfterFailed_NewIntentConfirms(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "failed", "blocked", "transfer_failed")
	b, err := e.retry(t, "2")
	if err != nil {
		t.Fatalf("RetrySettlement: %v", err)
	}
	if b.GetTransferIntentKey() != e.first()+":2" || b.GetBlockReason() != "" || b.GetTxHash() != "" {
		t.Fatalf("batch %v right after the retry, want the :2 key, no block and no old hash", b)
	}
	e.requireSettledByRetry(t)
}

func TestRetrySettlement_AfterCancelled_NewIntentConfirms(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "cancelled", "blocked", "transfer_cancelled")
	if _, err := e.retry(t, "2"); err != nil {
		t.Fatalf("RetrySettlement: %v", err)
	}
	e.requireSettledByRetry(t)
}

func (e *env) requireRetryRefused(t *testing.T, n string) {
	t.Helper()
	if _, err := e.retry(t, n); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("RetrySettlement :%s: %v, want FailedPrecondition", n, err)
	}
	if got := e.treasury.Effects(e.first() + ":" + n); got != 0 {
		t.Fatalf("%d transfers under :%s, want none", got, n)
	}
}

func TestRetrySettlement_WhileUnverified_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "unverified", "blocked", "transfer_unverified")
	e.requireRetryRefused(t, "2")
	if b := e.batch(t); b.GetStatus() != "blocked" || b.GetTransferIntentKey() != e.first() {
		t.Fatalf("batch %v, want still blocked on %s", b, e.first())
	}
}

func TestRetrySettlement_WhileSubmitted_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "submitted", "settling", "")
	e.requireRetryRefused(t, "2")
}

func TestRetrySettlement_StaleKey_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "failed", "blocked", "transfer_failed")
	e.requireRetryRefused(t, "3") // a skipped n
	if _, err := e.retry(t, "2"); err != nil {
		t.Fatal(err)
	}
	if err := e.wait(t); err != nil {
		t.Fatal(err)
	}
	e.requireRetryRefused(t, "3") // the day is settled
}

func TestResolveUnverified_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "unverified", "blocked", "transfer_unverified")
	idempotencytest.Duplicate(t, e.resolveOnce(t))
	e.requireOneCancel(t)
}

func TestResolveUnverified_Concurrent(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "unverified", "blocked", "transfer_unverified")
	idempotencytest.Concurrent(t, 5, e.resolveOnce(t))
	e.requireOneCancel(t)
}

func (e *env) requireOneCancel(t *testing.T) {
	t.Helper()
	got, err := e.resolveOnce(t)()
	if want := "cancelling|cancel:" + e.first() + "|transfer_unverified"; err != nil || got != want {
		t.Fatalf("ResolveUnverified = %q, %v, want %q", got, err, want)
	}
	if n := e.treasury.Effects("cancel:" + e.first()); n != 1 {
		t.Fatalf("%d cancels, want 1", n)
	}
}

func TestResolveUnverified_CancelConfirms_BlocksCancelledThenRetryPays(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "unverified", "blocked", "transfer_unverified")
	if _, err := e.resolve(t); err != nil {
		t.Fatalf("ResolveUnverified: %v", err)
	}
	e.treasury.Cancel(e.first()) // the cancel confirmed: treasury ends the transfer cancelled
	deadline := time.Now().Add(time.Minute)
	for e.batch(t).GetBlockReason() != "transfer_cancelled" {
		if time.Now().After(deadline) {
			t.Fatalf("batch %v, want blocked by transfer_cancelled", e.batch(t))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := e.count(t, `select count(*) from outbox where event_type = 'settlement.blocked'`); n != 2 {
		t.Fatalf("%d settlement.blocked events, want 2: transfer_unverified, then transfer_cancelled", n)
	}
	if _, err := e.retry(t, "2"); err != nil {
		t.Fatalf("RetrySettlement: %v", err)
	}
	e.requireSettledByRetry(t)
}

func TestResolveUnverified_NotUnverified_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.paying(t, "submitted", "settling", "")
	_, err := e.resolve(t)
	if status.Code(err) != codes.FailedPrecondition || !strings.HasPrefix(status.Convert(err).Message(), "not_unverified") {
		t.Fatalf("ResolveUnverified of a submitted transfer: %v, want FailedPrecondition not_unverified", err)
	}
	if n := e.treasury.Effects("cancel:" + e.first()); n != 0 {
		t.Fatalf("%d cancels, want none", n)
	}
}
