//go:build integration

package dayclose_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

// cards registers every record's card with policy, as an account whose ledger account ID differs from its own, and
// that ledger account with its customer code. It returns the ledger account ID of each card number.
func (e *env) cards(t *testing.T, recs []pourtest.Record) map[string]string {
	t.Helper()
	ledgerIDs := map[string]string{}
	for _, r := range recs {
		if _, ok := ledgerIDs[r.PAN]; ok {
			continue
		}
		account, ledgerID := uuid.NewString(), uuid.NewString()
		e.policy.AddCard(pan.Hash(e.secret, r.PAN), account, ledgerID)
		e.ledger.AddAccount(ledgerID, "customer:"+account)
		ledgerIDs[r.PAN] = ledgerID
	}
	return ledgerIDs
}

// accept serves recs as date's file, fetches it and validates it.
func (e *env) accept(t *testing.T, date string, recs []pourtest.Record) dayclose.FileRef {
	t.Helper()
	e.sim.Serve(date, pourtest.File(t, date, recs, nil))
	ref := e.mustFetch(t, date)
	if err := e.validate(ref); err != nil {
		t.Fatalf("ValidateFile(%s): %v", date, err)
	}
	return ref
}

func (e *env) post(ref dayclose.FileRef) error {
	_, err := e.acts.ExecuteActivity("PostRecords", ref)
	return err
}

// posted decodes every clearing.record.posted in the outbox.
func (e *env) posted(t *testing.T) []*eventsv1.ClearingRecordPosted {
	t.Helper()
	return outboxPayloads[eventsv1.ClearingRecordPosted](t, e, "clearing.record.posted")
}

// stored lists one file's records as "seq status match_kind ledger_tx_id", by seq; NULL shows as "-".
func (e *env) stored(t *testing.T, ref dayclose.FileRef) []string {
	t.Helper()
	out, err := e.storedErr(ref)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// storedErr is stored for goroutines other than the test's, where t.Fatal is not allowed.
func (e *env) storedErr(ref dayclose.FileRef) ([]string, error) {
	rows, err := e.db.Owner.Query(context.Background(),
		`select seq, status, coalesce(match_kind, '-'), coalesce(ledger_tx_id, '-') from clearing_records where file_id = $1 order by seq`, ref.FileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var seq int32
		var status, match, tx string
		if err := rows.Scan(&seq, &status, &match, &tx); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%d %s %s %s", seq, status, match, tx))
	}
	return out, rows.Err()
}

func key(ref dayclose.FileRef, seq int32) string { return fmt.Sprintf("clr:%s:%d", ref.FileID, seq) }

func purchase(seq int32, lifecycle, number string, amount int64, final bool) pourtest.Record {
	return pourtest.Record{Seq: seq, LifecycleID: lifecycle, Kind: "purchase", PAN: number, AmountMinor: amount, Currency: "USD",
		Final: final, MCC: "5814", Merchant: "Coffee & Co", ApprovalCode: "A00001"}
}

func cardNumber(t *testing.T) string {
	t.Helper()
	n, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPostRecords_Tip_PostsClearedAmount(t *testing.T) {
	e := newEnv(t)
	recs := []pourtest.Record{purchase(1, "L-tip", cardNumber(t), 540, true)}
	ledgerIDs := e.cards(t, recs)
	ref := e.accept(t, day, recs)
	e.ledger.Reply("L-tip", ledgerv1.MatchKind_MATCH_KIND_MATCHED,
		&ledgerv1.Hold{AuthorizedMinor: 450, CapturedMinor: 540, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	c := e.ledger.Captures()
	if len(c) != 1 {
		t.Fatalf("%d CaptureHold calls, want 1", len(c))
	}
	if c[0].GetIdempotencyKey() != key(ref, 1) || c[0].GetAccountId() != ledgerIDs[recs[0].PAN] || c[0].GetLifecycleId() != "L-tip" ||
		c[0].GetAmount().GetAmountMinor() != 540 || c[0].GetAmount().GetCurrency() != "USD" || !c[0].GetFinal() || c[0].GetBusinessDate() != day {
		t.Fatalf("CaptureHold = %v, want key %s, ledger account %s, 540 USD final on %s", c[0], key(ref, 1), ledgerIDs[recs[0].PAN], day)
	}
	if got, want := e.stored(t, ref), []string{"1 posted matched " + e.ledger.TxID(key(ref, 1))}; !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	if p := e.posted(t); len(p) != 1 || p[0].GetMatchKind() != "matched" || p[0].GetAmountMinor() != 540 {
		t.Fatalf("posted %v, want one matched 540", p)
	}
	if ex := e.exceptions(t); len(ex) != 0 {
		t.Fatalf("exceptions %v, want none for a tip", ex)
	}
}

func TestPostRecords_PartialThenFinal(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	first := []pourtest.Record{purchase(1, "L-split", number, 2500, false)}
	e.cards(t, first)
	firstRef := e.accept(t, "2026-12-04", first)
	e.ledger.Reply("L-split", ledgerv1.MatchKind_MATCH_KIND_MATCHED,
		&ledgerv1.Hold{AuthorizedMinor: 6000, CapturedMinor: 2500, HeldMinor: 3500, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE})
	if err := e.post(firstRef); err != nil {
		t.Fatal(err)
	}
	secondRef := e.accept(t, day, []pourtest.Record{purchase(1, "L-split", number, 3500, true)})
	e.ledger.Reply("L-split", ledgerv1.MatchKind_MATCH_KIND_MATCHED,
		&ledgerv1.Hold{AuthorizedMinor: 6000, CapturedMinor: 6000, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	if err := e.post(secondRef); err != nil {
		t.Fatal(err)
	}
	c := e.ledger.Captures()
	if len(c) != 2 {
		t.Fatalf("%d CaptureHold calls, want 2", len(c))
	}
	got := fmt.Sprintf("%s %s %d %v|%s %s %d %v",
		c[0].GetLifecycleId(), c[0].GetIdempotencyKey(), c[0].GetAmount().GetAmountMinor(), c[0].GetFinal(),
		c[1].GetLifecycleId(), c[1].GetIdempotencyKey(), c[1].GetAmount().GetAmountMinor(), c[1].GetFinal())
	want := fmt.Sprintf("L-split %s 2500 false|L-split %s 3500 true", key(firstRef, 1), key(secondRef, 1))
	if got != want {
		t.Fatalf("CaptureHold calls %q, want %q", got, want)
	}
	for _, ref := range []dayclose.FileRef{firstRef, secondRef} {
		if got, want := e.stored(t, ref), []string{"1 posted matched " + e.ledger.TxID(key(ref, 1))}; !slices.Equal(got, want) {
			t.Fatalf("records of %s %q, want %q", ref.BusinessDate, got, want)
		}
	}
	if ex := e.exceptions(t); len(ex) != 0 {
		t.Fatalf("exceptions %v, want none", ex)
	}
}

// postOneWithException posts one purchase under the scripted reply (none when kind is unspecified) and checks the stored
// match kind and the one exception it raised.
func postOneWithException(t *testing.T, kind ledgerv1.MatchKind, hold *ledgerv1.Hold, wantMatch, wantException string) {
	t.Helper()
	e := newEnv(t)
	recs := []pourtest.Record{purchase(1, "L-x", cardNumber(t), 700, true)}
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	if kind != ledgerv1.MatchKind_MATCH_KIND_UNSPECIFIED {
		e.ledger.Reply("L-x", kind, hold)
	}
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if got, want := e.stored(t, ref), []string{"1 posted " + wantMatch + " " + e.ledger.TxID(key(ref, 1))}; !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	if p := e.posted(t); len(p) != 1 || p[0].GetMatchKind() != wantMatch {
		t.Fatalf("posted %v, want one %s", p, wantMatch)
	}
	ex := e.exceptions(t)
	if len(ex) != 1 || ex[0].GetType() != wantException || ex[0].GetFileId() != ref.FileID || ex[0].GetSeq() != 1 ||
		ex[0].GetLifecycleId() != "L-x" || ex[0].GetBusinessDate() != day || ex[0].GetDetail() != "" {
		t.Fatalf("exceptions %v, want one %s for seq 1 of %s", ex, wantException, ref.FileID)
	}
}

func TestPostRecords_ForcePost_RaisesException(t *testing.T) {
	postOneWithException(t, ledgerv1.MatchKind_MATCH_KIND_UNSPECIFIED, nil, "force_post", "force_post")
}

func TestPostRecords_AlreadyCaptured_RaisesOverCapture(t *testing.T) {
	postOneWithException(t, ledgerv1.MatchKind_MATCH_KIND_LATE,
		&ledgerv1.Hold{AuthorizedMinor: 700, CapturedMinor: 700, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED}, "late", "over_capture")
}

func TestPostRecords_LateAfterExpiry_RaisesLateClearing(t *testing.T) {
	postOneWithException(t, ledgerv1.MatchKind_MATCH_KIND_LATE,
		&ledgerv1.Hold{AuthorizedMinor: 700, Status: ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED}, "late", "late_clearing")
}

func TestPostRecords_UnknownCard_NotPosted_BlocksBatch(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.cards(t, []pourtest.Record{recs[0]})
	ref := e.accept(t, day, recs)
	e.ledger.Reply("L1", ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	if err := e.post(ref); err != nil {
		t.Fatalf("PostRecords: %v, want nil: an unknown card never fails the run", err)
	}
	want := []string{"1 posted matched " + e.ledger.TxID(key(ref, 1)), "2 unknown_card - -", "3 posted - " + e.ledger.TxID(key(ref, 3))}
	if got := e.stored(t, ref); !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	for _, c := range e.ledger.Captures() {
		if c.GetIdempotencyKey() == key(ref, 2) {
			t.Fatal("the unknown card's record reached the ledger")
		}
	}
	for _, p := range e.ledger.Posts() {
		if p.GetIdempotencyKey() == key(ref, 2) {
			t.Fatal("the unknown card's record was posted to the ledger")
		}
	}
	if n := e.ledger.Effects(key(ref, 2)); n != 0 {
		t.Fatalf("%d ledger effects under the unknown card's key, want 0", n)
	}
	ex := e.exceptions(t)
	if len(ex) != 1 || ex[0].GetType() != "unknown_card" || ex[0].GetSeq() != 2 || ex[0].GetFileId() != ref.FileID || ex[0].GetLifecycleId() != "L2" {
		t.Fatalf("exceptions %v, want one unknown_card for seq 2", ex)
	}
	if status, fileID, count := e.batch(t, day); status != "blocked" || fileID != ref.FileID || count != 3 {
		t.Fatalf("batch %s, file %s, %d records; want blocked, %s, 3", status, fileID, count, ref.FileID)
	}

	outbox, calls := e.count(t, `select count(*) from outbox`), len(e.ledger.Captures())+len(e.ledger.Posts())+len(e.ledger.Balances())+e.policy.Calls()
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `select count(*) from outbox`); n != outbox {
		t.Fatalf("second run added %d events", n-outbox)
	}
	if n := len(e.ledger.Captures()) + len(e.ledger.Posts()) + len(e.ledger.Balances()) + e.policy.Calls(); n != calls {
		t.Fatalf("second run made %d policy or ledger calls", n-calls)
	}
}

func TestPostRecords_Refund_CreditsCustomer(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	ledgerID := uuid.NewString()
	e.policy.AddCard(pan.Hash(e.secret, number), "main-account", ledgerID)
	e.ledger.AddAccount(ledgerID, "customer:a:agent:b")
	ref := e.accept(t, day, []pourtest.Record{{Seq: 1, LifecycleID: "L-r", Kind: "refund", PAN: number, AmountMinor: 540,
		Currency: "USD", InterchangeMinor: 2, MCC: "5814", Merchant: "Coffee & Co"}})
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if b := e.ledger.Balances(); len(b) != 1 || b[0].GetAccountId() != ledgerID {
		t.Fatalf("GetBalance calls %v, want one for ledger account %s", b, ledgerID)
	}
	p := e.ledger.Posts()
	if len(p) != 1 {
		t.Fatalf("%d PostTransaction calls, want 1", len(p))
	}
	if p[0].GetType() != "refund" || p[0].GetIdempotencyKey() != key(ref, 1) || p[0].GetBusinessDate() != day {
		t.Fatalf("PostTransaction = %v, want a refund under %s on %s", p[0], key(ref, 1), day)
	}
	var entries []string
	for _, en := range p[0].GetEntries() {
		entries = append(entries, fmt.Sprintf("%s %s %d", en.GetDirection(), en.GetAccountCode(), en.GetAmountMinor()))
	}
	if want := []string{"DIRECTION_DEBIT network_payable 538", "DIRECTION_DEBIT interchange_revenue 2", "DIRECTION_CREDIT customer:a:agent:b 540"}; !slices.Equal(entries, want) {
		t.Fatalf("entries %q, want %q", entries, want)
	}
	var recordID string
	if err := e.db.Owner.QueryRow(context.Background(), `select id::text from clearing_records where file_id = $1`, ref.FileID).Scan(&recordID); err != nil {
		t.Fatal(err)
	}
	fields := p[0].GetReference().GetFields()
	if fields["lifecycle_id"].GetStringValue() != "L-r" || fields["clearing_record_id"].GetStringValue() != recordID {
		t.Fatalf("reference %v, want lifecycle L-r and clearing record %s", p[0].GetReference(), recordID)
	}
	if got, want := e.stored(t, ref), []string{"1 posted - " + e.ledger.TxID(key(ref, 1))}; !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	if ev := e.posted(t); len(ev) != 1 || ev[0].GetKind() != "refund" || ev[0].GetMatchKind() != "" || ev[0].GetLedgerTransactionId() != e.ledger.TxID(key(ref, 1)) {
		t.Fatalf("posted %v, want one refund with no match kind", ev)
	}
	if ex := e.exceptions(t); len(ex) != 0 {
		t.Fatalf("exceptions %v, want none", ex)
	}
}

func TestPostRecords_RerunMidFile_PostsEachOnce(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	recs := []pourtest.Record{purchase(1, "L1", number, 100, true), purchase(2, "L2", number, 200, true), purchase(3, "L3", number, 300, true)}
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	for _, r := range recs {
		e.ledger.Reply(r.LifecycleID, ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	}
	e.ledger.LoseReplyOnce(key(ref, 2))
	err := e.post(ref)
	var appErr *temporal.ApplicationError
	if err == nil || errors.As(err, &appErr) && appErr.NonRetryable() {
		t.Fatalf("PostRecords with a lost ledger reply: %v, want a retryable error", err)
	}
	want := []string{"1 posted matched " + e.ledger.TxID(key(ref, 1)), "2 pending - -", "3 pending - -"}
	if got := e.stored(t, ref); !slices.Equal(got, want) {
		t.Fatalf("records after the first run %q, want %q", got, want)
	}

	before := len(e.ledger.Captures())
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, c := range e.ledger.Captures()[before:] {
		keys = append(keys, c.GetIdempotencyKey())
	}
	if want := []string{key(ref, 2), key(ref, 3)}; !slices.Equal(keys, want) {
		t.Fatalf("second run sent %q, want %q", keys, want)
	}
	want = []string{"1 posted matched " + e.ledger.TxID(key(ref, 1)), "2 posted matched " + e.ledger.TxID(key(ref, 2)), "3 posted matched " + e.ledger.TxID(key(ref, 3))}
	if got := e.stored(t, ref); !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	e.requirePostedOnce(t, ref, recs)
}

// requirePostedOnce checks the effect of posting recs: one ledger transaction per record and one posted event each.
func (e *env) requirePostedOnce(t *testing.T, ref dayclose.FileRef, recs []pourtest.Record) {
	t.Helper()
	for _, r := range recs {
		if n := e.ledger.Effects(key(ref, r.Seq)); n != 1 {
			t.Errorf("seq %d: %d ledger transactions, want 1", r.Seq, n)
		}
	}
	if n := len(e.ledger.Keys()); n != len(recs) {
		t.Errorf("%d ledger keys, want %d", n, len(recs))
	}
	var seqs []int32
	for _, p := range e.posted(t) {
		seqs = append(seqs, p.GetSeq())
	}
	slices.Sort(seqs)
	var want []int32
	for _, r := range recs {
		want = append(want, r.Seq)
	}
	if !slices.Equal(seqs, want) {
		t.Errorf("posted events for seqs %v, want one each for %v", seqs, want)
	}
}

func TestPostRecords_InterchangeOff_TwoEntries(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	recs := []pourtest.Record{purchase(1, "L1", number, 540, true),
		{Seq: 2, LifecycleID: "L1", Kind: "refund", PAN: number, AmountMinor: 540, Currency: "USD", MCC: "5814", Merchant: "Coffee & Co"}}
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	e.ledger.Reply("L1", ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if c := e.ledger.Captures(); len(c) != 1 || c[0].GetInterchangeMinor() != 0 {
		t.Fatalf("CaptureHold calls %v, want one with interchange 0", c)
	}
	p := e.ledger.Posts()
	if len(p) != 1 || len(p[0].GetEntries()) != 2 {
		t.Fatalf("PostTransaction calls %v, want one with two entries", p)
	}
	for _, en := range p[0].GetEntries() {
		if en.GetAccountCode() == "interchange_revenue" {
			t.Fatalf("refund entries %v hold an interchange_revenue leg", p[0].GetEntries())
		}
	}
}

// postCall runs PostRecords on acts and names the result by the stored records.
func (e *env) postCall(acts func() error, ref dayclose.FileRef) func() (string, error) {
	return func() (string, error) {
		if err := acts(); err != nil {
			return "", err
		}
		out, err := e.storedErr(ref)
		return strings.Join(out, "|"), err
	}
}

func TestPostRecords_Duplicate(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	idempotencytest.Duplicate(t, e.postCall(func() error { return e.post(ref) }, ref))
	e.requirePostedOnce(t, ref, recs)
}

func TestPostRecords_Concurrent(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	idempotencytest.Concurrent(t, 4, e.postCall(func() error {
		_, err := newActs(e.a).ExecuteActivity("PostRecords", ref)
		return err
	}, ref))
	e.requirePostedOnce(t, ref, recs)
}

func TestPostRecords_EmptyFile_NoCalls(t *testing.T) {
	e := newEnv(t)
	ref := e.accept(t, day, nil)
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if n := e.policy.Calls() + len(e.ledger.Captures()) + len(e.ledger.Posts()) + len(e.ledger.Balances()); n != 0 {
		t.Fatalf("%d policy or ledger calls for an empty file, want 0", n)
	}
}

// The crash point fires once, on the middle record, after the ledger committed it and before pour marked it posted: the
// worst moment, which only the clr:<file_id>:<seq> key makes safe to post again.
func TestPostRecords_CrashPoint_AfterTheLedgerCommitsHalfTheFile(t *testing.T) {
	e := newEnv(t)
	number := cardNumber(t)
	recs := []pourtest.Record{purchase(1, "L1", number, 100, true), purchase(2, "L2", number, 200, true), purchase(3, "L3", number, 300, true),
		{Seq: 4, LifecycleID: "L1", Kind: "refund", PAN: number, AmountMinor: 100, Currency: "USD", MCC: "5814", Merchant: "Coffee & Co"}}
	e.cards(t, recs)
	ref := e.accept(t, day, recs)
	for _, r := range recs[:3] {
		e.ledger.Reply(r.LifecycleID, ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	}
	var fired []string
	e.a.Crash = func(k string) {
		fired = append(fired, k)
		if n := e.ledger.Effects(k); n != 1 {
			t.Errorf("at the crash point the ledger has %d transactions for %s, want the committed one", n, k)
		}
		want := []string{"1 posted matched " + e.ledger.TxID(key(ref, 1)), "2 pending - -", "3 pending - -", "4 pending - -"}
		if got := e.stored(t, ref); !slices.Equal(got, want) {
			t.Errorf("records at the crash point %q, want %q", got, want)
		}
	}
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if want := []string{key(ref, 2)}; !slices.Equal(fired, want) {
		t.Fatalf("crash point fired for %q, want once for %q", fired, want)
	}
	e.requirePostedOnce(t, ref, recs)

	fired = nil
	e.a.Crash, e.a.CrashAfter = func(k string) { fired = append(fired, k) }, 4
	ref2 := e.accept(t, "2026-12-06", recs)
	if err := e.post(ref2); err != nil {
		t.Fatal(err)
	}
	if want := []string{key(ref2, 4)}; !slices.Equal(fired, want) {
		t.Fatalf("crash point with CrashAfter 4 fired for %q, want once for the refund %q", fired, want)
	}
}
