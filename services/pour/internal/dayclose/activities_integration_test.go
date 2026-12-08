//go:build integration

package dayclose_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/pan"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

func TestMain(m *testing.M) { os.Exit(pourtest.Main(m)) }

type env struct {
	db       *pourtest.DB
	sim      *pourtest.NetworkSim
	secret   []byte
	ledger   *pourtest.FakeLedger
	policy   *pourtest.FakePolicy
	treasury *pourtest.FakeTreasury
	recon    *pourtest.FakeRecon
	clock    *clock.Fake
	a        *dayclose.Activities
	acts     *testsuite.TestActivityEnvironment
}

// newEnv runs the real activities through Temporal's activity test environment (activity.GetInfo needs it), as
// pour_app with a two-connection pool.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{db: pourtest.New(t), sim: pourtest.StartNetworkSim(t), secret: pourtest.HMACSecret(t),
		ledger: pourtest.NewFakeLedger(), policy: pourtest.NewFakePolicy(), treasury: pourtest.NewFakeTreasury(),
		recon: pourtest.NewFakeRecon(), clock: clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC))}
	e.a = &dayclose.Activities{
		Pool: e.db.AppPool(2), HTTP: &http.Client{Timeout: 10 * time.Second}, NetworkSimURL: e.sim.URL, PANKey: e.secret,
		Clock: e.clock, Ledger: e.ledger, Policy: e.policy, Treasury: e.treasury, Recon: e.recon,
		NetworkConfirmTimeout: 10 * time.Minute,
	}
	e.acts = newActs(e.a)
	return e
}

func newActs(a *dayclose.Activities) *testsuite.TestActivityEnvironment {
	var suite testsuite.WorkflowTestSuite
	acts := suite.NewTestActivityEnvironment()
	acts.RegisterActivity(a)
	return acts
}

func (e *env) fetch(t *testing.T, date string) (dayclose.FileRef, error) {
	t.Helper()
	v, err := e.acts.ExecuteActivity("FetchFile", date)
	if err != nil {
		return dayclose.FileRef{}, err
	}
	var ref dayclose.FileRef
	if err := v.Get(&ref); err != nil {
		t.Fatal(err)
	}
	return ref, nil
}

func (e *env) mustFetch(t *testing.T, date string) dayclose.FileRef {
	t.Helper()
	ref, err := e.fetch(t, date)
	if err != nil {
		t.Fatalf("FetchFile(%s): %v", date, err)
	}
	return ref
}

func (e *env) validate(ref dayclose.FileRef) error {
	_, err := e.acts.ExecuteActivity("ValidateFile", ref)
	return err
}

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (e *env) fileStatus(t *testing.T, ref dayclose.FileRef) string {
	t.Helper()
	var s string
	if err := e.db.Owner.QueryRow(context.Background(), `select status from clearing_files where id = $1`, ref.FileID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) batch(t *testing.T, date string) (status, fileID string, recordCount int) {
	t.Helper()
	err := e.db.Owner.QueryRow(context.Background(),
		`select status, coalesce(file_id::text, ''), record_count from settlement_batches where business_date = $1`, date).
		Scan(&status, &fileID, &recordCount)
	if err != nil {
		t.Fatal(err)
	}
	return status, fileID, recordCount
}

// exceptions decodes every clearing.exception in the outbox.
func (e *env) exceptions(t *testing.T) []*eventsv1.ClearingException {
	t.Helper()
	return outboxPayloads[eventsv1.ClearingException](t, e, "clearing.exception")
}

// outboxPayloads decodes the payload of every outbox event of one type, in insert order.
func outboxPayloads[M any, PM interface {
	*M
	proto.Message
}](t *testing.T, e *env, eventType string) []PM {
	t.Helper()
	rows, err := e.db.Owner.Query(context.Background(), `select payload from outbox where event_type = $1 order by id`, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []PM
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		var envl eventsv1.Envelope
		msg := PM(new(M))
		if err := proto.Unmarshal(payload, &envl); err != nil {
			t.Fatal(err)
		}
		if err := envl.GetPayload().UnmarshalTo(msg); err != nil {
			t.Fatal(err)
		}
		out = append(out, msg)
	}
	return out
}

func requireBadFile(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != dayclose.BadFileType || !appErr.NonRetryable() {
		t.Fatalf("error = %v, want the non-retryable %s", err, dayclose.BadFileType)
	}
}

func records(t *testing.T) []pourtest.Record {
	t.Helper()
	first, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pan.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	return []pourtest.Record{
		{Seq: 1, LifecycleID: "L1", Kind: "purchase", PAN: first, AmountMinor: 450, Currency: "USD", InterchangeMinor: 12, Final: true, MCC: "5814", Merchant: "Coffee & Co", ApprovalCode: "A00001"},
		{Seq: 2, LifecycleID: "L2", Kind: "purchase", PAN: second, AmountMinor: 1299, Currency: "USD", InterchangeMinor: 24, MCC: "5411", Merchant: "Grocer", ApprovalCode: "A00002"},
		{Seq: 3, LifecycleID: "L1", Kind: "refund", PAN: first, AmountMinor: 100, Currency: "USD", MCC: "5814", Merchant: "Coffee & Co"},
	}
}

const day = "2026-12-05"

func TestFetchFile_SameBytesTwice_OneFileRow(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(day, pourtest.File(t, day, records(t), nil))
	first, second := e.mustFetch(t, day), e.mustFetch(t, day)
	if first != second {
		t.Fatalf("second FetchFile = %+v, want %+v", second, first)
	}
	if n := e.count(t, `select count(*) from clearing_files`); n != 1 {
		t.Fatalf("%d file rows, want 1", n)
	}
}

func TestStoredFile_HasNoCardNumber(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.sim.Serve(day, pourtest.File(t, day, recs, nil))
	good := e.mustFetch(t, day)
	if err := e.validate(good); err != nil {
		t.Fatal(err)
	}
	e.cards(t, recs)
	for _, r := range recs {
		e.ledger.Reply(r.LifecycleID, ledgerv1.MatchKind_MATCH_KIND_MATCHED, &ledgerv1.Hold{Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED})
	}
	if err := e.post(good); err != nil {
		t.Fatal(err)
	}
	if n := len(e.posted(t)); n != len(recs) {
		t.Fatalf("%d records posted, want %d", n, len(recs))
	}
	e.sim.Serve(day, pourtest.File(t, day, recs, pourtest.BadTotal))
	requireBadFile(t, e.validate(e.mustFetch(t, day)))

	ctx := context.Background()
	cols, err := e.db.Owner.Query(ctx, `select table_name, column_name from information_schema.columns
		where table_schema = 'public' and table_name in ('clearing_files', 'clearing_records', 'settlement_batches', 'outbox')
		  and data_type in ('text', 'bytea')`)
	if err != nil {
		t.Fatal(err)
	}
	var targets [][2]string
	for cols.Next() {
		var tbl, col string
		if err := cols.Scan(&tbl, &col); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, [2]string{tbl, col})
	}
	cols.Close()
	if len(targets) < 10 {
		t.Fatalf("only %d text and bytea columns found: %v", len(targets), targets)
	}
	for _, tc := range targets {
		rows, err := e.db.Owner.Query(ctx, fmt.Sprintf(`select %s::bytea from %s where %[1]s is not null`, tc[1], tc[0]))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v []byte
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			for _, r := range recs {
				if bytes.Contains(v, []byte(r.PAN)) {
					t.Errorf("%s.%s holds a card number", tc[0], tc[1])
				}
				if tc[0] == "outbox" && bytes.Contains(v, pan.Hash(e.secret, r.PAN)) {
					t.Errorf("outbox.%s holds a card hash", tc[1])
				}
			}
		}
		rows.Close()
	}
	for _, r := range recs {
		var got []byte
		err := e.db.Owner.QueryRow(ctx, `select r.pan_hmac from clearing_records r join clearing_files f on f.id = r.file_id
			where f.status = 'validated' and r.seq = $1`, r.Seq).Scan(&got)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, pan.Hash(e.secret, r.PAN)) {
			t.Errorf("seq %d: pan_hmac is not pan.Hash of its card number", r.Seq)
		}
	}
}

func TestFetchFile_NotCutYet_RetryableAndStoresNothing(t *testing.T) {
	e := newEnv(t)
	_, err := e.fetch(t, day)
	if err == nil {
		t.Fatal("FetchFile succeeded before the file was cut")
	}
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.NonRetryable() {
		t.Fatalf("error = %v, want a retryable one", err)
	}
	if n := e.count(t, `select count(*) from clearing_files`); n != 0 {
		t.Fatalf("%d file rows, want 0", n)
	}
	if e.sim.Gets(day) != 1 {
		t.Fatalf("network-sim was asked %d times, want 1", e.sim.Gets(day))
	}
}

func TestFetchFile_Malformed_StoredWithoutBytes_ThenRejected(t *testing.T) {
	e := newEnv(t)
	good := pourtest.File(t, day, records(t), nil)
	lines := bytes.SplitAfter(good, []byte("\n"))
	number := records(t)[0].PAN
	// A record line cut short: not JSON, and it holds a card number that must not reach an error.
	lines[1] = []byte(`{"type":"record","seq":1,"pan":"` + number + `","amount_minor":` + "\n")
	e.sim.Serve(day, bytes.Join(lines, nil))

	ref := e.mustFetch(t, day)
	var stored []byte
	var bodySHA *string
	var status string
	err := e.db.Owner.QueryRow(context.Background(), `select bytes, body_sha256, status from clearing_files where id = $1`, ref.FileID).
		Scan(&stored, &bodySHA, &status)
	if err != nil {
		t.Fatal(err)
	}
	if stored != nil || bodySHA != nil || status != "received" {
		t.Fatalf("stored %d bytes, body_sha256 %v, status %q; want no bytes, no body hash, received", len(stored), bodySHA, status)
	}
	err = e.validate(ref)
	requireBadFile(t, err)
	if !strings.Contains(err.Error(), "malformed") || strings.Contains(err.Error(), number) {
		t.Fatalf("error %q: want malformed and no card number", err)
	}
	if got := e.fileStatus(t, ref); got != "rejected" {
		t.Fatalf("file status %q, want rejected", got)
	}
	if ex := e.exceptions(t); len(ex) != 1 || ex[0].GetDetail() != "malformed" {
		t.Fatalf("exceptions %v, want one with detail malformed", ex)
	}
}

func TestFetchFile_CorrectedFileAfterReject_NewRow(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.sim.Serve(day, pourtest.File(t, day, recs, pourtest.BadTotal))
	bad := e.mustFetch(t, day)
	requireBadFile(t, e.validate(bad))
	e.sim.Serve(day, pourtest.File(t, day, recs, nil))
	good := e.mustFetch(t, day)
	if err := e.validate(good); err != nil {
		t.Fatal(err)
	}
	if good.FileID == bad.FileID || good.SHA256 == bad.SHA256 {
		t.Fatalf("corrected file %+v reused the rejected one %+v", good, bad)
	}
	if n := e.count(t, `select count(*) from clearing_files where business_date = $1`, day); n != 2 {
		t.Fatalf("%d file rows, want 2", n)
	}
	if n := e.count(t, `select count(distinct body_sha256) from clearing_files`); n != 1 {
		t.Fatalf("%d distinct body hashes, want the same one for both files", n)
	}
}

func TestValidateFile_BadTotal_RejectsFileBlocksBatchOneException(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(day, pourtest.File(t, day, records(t), pourtest.BadTotal))
	ref := e.mustFetch(t, day)
	requireBadFile(t, e.validate(ref))
	if got := e.fileStatus(t, ref); got != "rejected" {
		t.Fatalf("file status %q, want rejected", got)
	}
	if status, _, _ := e.batch(t, day); status != "blocked" {
		t.Fatalf("batch status %q, want blocked", status)
	}
	ex := e.exceptions(t)
	if len(ex) != 1 || ex[0].GetType() != "bad_file" || ex[0].GetDetail() != "totals" || ex[0].GetFileId() != ref.FileID || ex[0].GetBusinessDate() != day {
		t.Fatalf("exceptions %v, want one bad_file for %s with detail totals", ex, ref.FileID)
	}
	if n := e.count(t, `select count(*) from outbox`); n != 1 {
		t.Fatalf("%d outbox rows, want 1", n)
	}
	if n := e.count(t, `select count(*) from clearing_records`); n != 0 {
		t.Fatalf("%d records stored from a rejected file", n)
	}
}

func rejectsWith(t *testing.T, body []byte, detail string) {
	t.Helper()
	e := newEnv(t)
	e.sim.Serve(day, body)
	ref := e.mustFetch(t, day)
	requireBadFile(t, e.validate(ref))
	if ex := e.exceptions(t); len(ex) != 1 || ex[0].GetDetail() != detail {
		t.Fatalf("exceptions %v, want one with detail %s", ex, detail)
	}
	if got := e.fileStatus(t, ref); got != "rejected" {
		t.Fatalf("file status %q, want rejected", got)
	}
}

func TestValidateFile_BadChecksum_Rejects(t *testing.T) {
	rejectsWith(t, pourtest.File(t, day, records(t), func(tr *pourtest.Trailer) { tr.SHA256 = strings.Repeat("0", 64) }), "checksum")
}

func TestValidateFile_BadRecordCount_Rejects(t *testing.T) {
	rejectsWith(t, pourtest.File(t, day, records(t), func(tr *pourtest.Trailer) { tr.RecordCount++ }), "record_count")
}

func TestValidateFile_RecordNotUSD_Rejects(t *testing.T) {
	for name, currency := range map[string]string{"empty": "", "other currency": "EUR"} {
		t.Run(name, func(t *testing.T) {
			recs := records(t)
			recs[1].Currency = currency
			rejectsWith(t, pourtest.File(t, day, recs, nil), "record")
		})
	}
}

func TestValidateFile_HeaderDateMismatch_Rejects(t *testing.T) {
	rejectsWith(t, pourtest.File(t, "2026-12-04", records(t), nil), "header")
}

func TestValidateFile_GoodFile_StoresPendingRecordsInSeqOrder(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	// Out of order in the file; stored and listed by seq.
	recs[0], recs[2] = recs[2], recs[0]
	e.sim.Serve(day, pourtest.File(t, day, recs, nil))
	ref := e.mustFetch(t, day)
	if err := e.validate(ref); err != nil {
		t.Fatal(err)
	}
	if got := e.fileStatus(t, ref); got != "validated" {
		t.Fatalf("file status %q, want validated", got)
	}
	status, fileID, count := e.batch(t, day)
	if status != "running" || fileID != ref.FileID || count != len(recs) {
		t.Fatalf("batch %s, file %s, %d records; want running, %s, %d", status, fileID, count, ref.FileID, len(recs))
	}
	rows, err := e.db.Owner.Query(context.Background(),
		`select seq, kind, amount_minor, interchange_minor, status, coalesce(approval_code, '') from clearing_records where file_id = $1 order by seq`, ref.FileID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int32
		var kind, status, approval string
		var amount, interchange int64
		if err := rows.Scan(&seq, &kind, &amount, &interchange, &status, &approval); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %d %d %s %s", seq, kind, amount, interchange, status, approval))
	}
	want := []string{"1 purchase 450 12 pending A00001", "2 purchase 1299 24 pending A00002", "3 refund 100 0 pending "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("records %q, want %q", got, want)
	}
	if n := e.count(t, `select count(*) from outbox`); n != 0 {
		t.Fatalf("%d outbox rows for a good file, want 0", n)
	}
}

func TestValidateFile_EmptyDay_Validates(t *testing.T) {
	e := newEnv(t)
	e.sim.Serve(day, pourtest.File(t, day, nil, nil))
	ref := e.mustFetch(t, day)
	if err := e.validate(ref); err != nil {
		t.Fatal(err)
	}
	if got := e.fileStatus(t, ref); got != "validated" {
		t.Fatalf("file status %q, want validated", got)
	}
	if status, fileID, count := e.batch(t, day); status != "running" || fileID != ref.FileID || count != 0 {
		t.Fatalf("batch %s, file %s, %d records", status, fileID, count)
	}
}

func TestValidateFile_Twice_SameOutcome(t *testing.T) {
	t.Run("good file", func(t *testing.T) {
		e := newEnv(t)
		e.sim.Serve(day, pourtest.File(t, day, records(t), nil))
		ref := e.mustFetch(t, day)
		for range 2 {
			if err := e.validate(ref); err != nil {
				t.Fatal(err)
			}
		}
		if n := e.count(t, `select count(*) from clearing_records`); n != 3 {
			t.Fatalf("%d records, want one set of 3", n)
		}
	})
	t.Run("bad file", func(t *testing.T) {
		e := newEnv(t)
		e.sim.Serve(day, pourtest.File(t, day, records(t), pourtest.BadTotal))
		ref := e.mustFetch(t, day)
		first, second := e.validate(ref), e.validate(ref)
		requireBadFile(t, first)
		requireBadFile(t, second)
		if first.Error() != second.Error() {
			t.Fatalf("second error %q, want %q", second, first)
		}
		if n := len(e.exceptions(t)); n != 1 {
			t.Fatalf("%d exceptions, want 1", n)
		}
		if status, _, _ := e.batch(t, day); status != "blocked" {
			t.Fatalf("batch status %q, want blocked", status)
		}
	})
}

// The file is all or nothing before anything posts: a file whose bad record sits past the crash point is rejected
// whole, so no record is stored, the ledger hears nothing and the crash point never fires.
func TestIngest_CrashBeforeAnyPost_NothingPosted(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	recs[len(recs)-1].Currency = "EUR"
	e.cards(t, recs)
	fired := 0
	e.a.Crash, e.a.CrashAfter = func(string) { fired++ }, 1
	e.sim.Serve(day, pourtest.File(t, day, recs, nil))
	ref := e.mustFetch(t, day)
	requireBadFile(t, e.validate(ref))
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `select count(*) from clearing_records`); n != 0 {
		t.Fatalf("%d records stored from a rejected file", n)
	}
	if n := len(e.ledger.Captures()) + len(e.ledger.Posts()) + len(e.ledger.Balances()); n != 0 || fired != 0 {
		t.Fatalf("%d ledger calls and %d crashes for a rejected file, want none", n, fired)
	}
}
