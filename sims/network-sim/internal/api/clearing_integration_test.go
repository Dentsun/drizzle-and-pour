//go:build integration

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

const today = "2026-12-05" // the open date at the start: the fake clock's

// authorized sends a tap for amount and returns its lifecycle ID.
func (e *env) authorized(t *testing.T, key string, amount int64) string {
	t.Helper()
	status, body := e.do(http.MethodPost, "/v1/authorizations", key, fmt.Sprintf(`{"pan":"9999420000000012","expiry":"2912","amount_minor":%d,"merchant_id":"SIMCOFFEE000001"}`, amount))
	if status != http.StatusOK {
		t.Fatalf("authorize: %d %s", status, body)
	}
	return field(t, body, "lifecycle_id")
}

func (e *env) capture(t *testing.T, key, lifecycle string, amount int64, final bool) (int, string) {
	t.Helper()
	return e.do(http.MethodPost, "/v1/captures", key, captureBody(lifecycle, amount, final))
}

func (e *env) refund(t *testing.T, key, lifecycle string, amount int64) (int, string) {
	t.Helper()
	return e.do(http.MethodPost, "/v1/refunds", key, fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":%d}`, lifecycle, amount))
}

func (e *env) closeDay(t *testing.T, key, body string) (int, string) {
	t.Helper()
	return e.do(http.MethodPost, "/v1/days/close", key, body)
}

func (e *env) file(t *testing.T, date string) string {
	t.Helper()
	status, body := e.do(http.MethodGet, "/v1/clearing-files/"+date, "", "")
	if status != http.StatusOK {
		t.Fatalf("file %s: %d %s", date, status, body)
	}
	return body
}

func captureBody(id string, amount int64, final bool) string {
	return fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":%d,"final":%v}`, id, amount, final)
}

// parsed is a served file split into its lines.
type parsed struct {
	header, trailer map[string]any
	records         []map[string]any
	raw             string
}

func parse(t *testing.T, file string) parsed {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(file, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("a file has at least a header and a trailer: %q", file)
	}
	p := parsed{raw: file}
	for i, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		switch {
		case i == 0:
			p.header = m
		case i == len(lines)-1:
			p.trailer = m
		default:
			p.records = append(p.records, m)
		}
	}
	return p
}

// hashOK reports whether the trailer's sha256 is that of every line before it, each with its newline.
func (p parsed) hashOK() bool {
	cut := strings.LastIndex(strings.TrimSuffix(p.raw, "\n"), "\n") + 1
	sum := sha256.Sum256([]byte(p.raw[:cut]))
	return p.trailer["sha256"] == hex.EncodeToString(sum[:])
}

func num(m map[string]any, k string) int64 { return int64(m[k].(float64)) }

func TestCloseDay_AdvancesBusinessDate(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	if status, body := e.capture(t, "c1", id, 450, true); status != http.StatusCreated || field(t, body, "business_date") != today {
		t.Fatalf("first capture: %d %s, want 201 on %s", status, body, today)
	}
	status, body := e.closeDay(t, "d1", `{}`)
	if status != http.StatusOK || field(t, body, "business_date") != today || field(t, body, "record_count") != "1" || field(t, body, "net_minor") != "450" {
		t.Fatalf("close: %d %s, want 200 for %s with 1 record and net 450", status, body, today)
	}
	id2 := e.authorized(t, "a2", 100)
	if _, body := e.capture(t, "c2", id2, 100, true); field(t, body, "business_date") != "2026-12-06" {
		t.Errorf("a capture after the cut is on %s, want 2026-12-06", field(t, body, "business_date"))
	}
	if _, body := e.closeDay(t, "d2", `{}`); field(t, body, "business_date") != "2026-12-06" {
		t.Errorf("the second close cut %s, want 2026-12-06", field(t, body, "business_date"))
	}
	// the clock does not move the date: only a close does
	e.clock.Advance(72 * time.Hour)
	if _, body := e.closeDay(t, "d3", `{}`); field(t, body, "business_date") != "2026-12-07" {
		t.Errorf("the third close cut %s, want 2026-12-07", field(t, body, "business_date"))
	}
}

func TestCloseDay_Twice_SameFile(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	_, first := e.closeDay(t, "d1", `{"business_date":"2026-12-05"}`)
	served := e.file(t, today)
	// A retry under a new key after a lost reply names the same date: it gets that file's totals and the date does not move.
	status, again := e.closeDay(t, "d2", `{"business_date":"2026-12-05"}`)
	if status != http.StatusOK || again != first {
		t.Errorf("second close: %d %s, want the first reply %s", status, again, first)
	}
	if e.file(t, today) != served {
		t.Error("the served file changed after the second close")
	}
	if n := e.count(t, "clearing_files"); n != 1 {
		t.Errorf("%d files, want 1", n)
	}
	if _, body := e.closeDay(t, "d3", `{}`); field(t, body, "business_date") != "2026-12-06" {
		t.Errorf("the next close cut %s, want 2026-12-06: the repeat must not have advanced the date", field(t, body, "business_date"))
	}
}

func TestCloseDay_DateChecks(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"a later date":      {`{"business_date":"2026-12-06"}`, http.StatusConflict, "date_not_open"},
		"an earlier date":   {`{"business_date":"2026-12-04"}`, http.StatusNotFound, "not_found"},
		"not a date":        {`{"business_date":"yesterday"}`, http.StatusBadRequest, "invalid_request"},
		"an unknown field":  {`{"date":"2026-12-05"}`, http.StatusBadRequest, "invalid_request"},
		"not a JSON object": {`[]`, http.StatusBadRequest, "invalid_request"},
	} {
		status, body := e.closeDay(t, "k-"+strings.ReplaceAll(name, " ", "-"), tc.body)
		if status != tc.status || field(t, body, "error") != tc.code {
			t.Errorf("%s: %d %s, want %d %s", name, status, body, tc.status, tc.code)
		}
	}
	if n := e.count(t, "clearing_files"); n != 0 {
		t.Errorf("%d files after refused closes, want 0", n)
	}
}

func TestCloseDay_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, call(e, "/v1/days/close", "d1", `{}`))
	if n := e.count(t, "clearing_files"); n != 1 {
		t.Errorf("%d files for one key, want 1", n)
	}
}

func TestCloseDay_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 8, call(e, "/v1/days/close", "d1", `{}`))
	if n := e.count(t, "clearing_files"); n != 1 {
		t.Errorf("%d files for one key under 8 concurrent calls, want 1", n)
	}
}

// A takeover of a stale claim re-runs the work of a close that may already have committed. It must return that file, not
// cut the next date.
func TestCloseDay_RerunWithTheSameSource_CutsOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first, err := e.handler.sim.CloseDay(ctx, "src", nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.handler.sim.CloseDay(ctx, "src", nil)
	if err != nil || second != first {
		t.Fatalf("rerun: %+v, %v, want %+v", second, err, first)
	}
	if n := e.count(t, "clearing_files"); n != 1 {
		t.Errorf("%d files, want 1", n)
	}
}

func TestCapture_AfterCut_GoesToNextDay(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 200, false)
	e.closeDay(t, "d1", `{}`)
	status, body := e.capture(t, "c2", id, 250, true)
	if status != http.StatusCreated || field(t, body, "business_date") != "2026-12-06" {
		t.Fatalf("capture after the cut: %d %s, want 201 on 2026-12-06", status, body)
	}
	if got := parse(t, e.file(t, today)); len(got.records) != 1 || num(got.records[0], "amount_minor") != 200 {
		t.Errorf("the file for %s holds %v, want the first capture only", today, got.records)
	}
	e.closeDay(t, "d2", `{}`)
	if got := parse(t, e.file(t, "2026-12-06")); len(got.records) != 1 || num(got.records[0], "amount_minor") != 250 {
		t.Errorf("the next day's file holds %v, want the second capture", got.records)
	}
}

// Captures racing the cut: each lands in exactly one file, and record numbers never repeat.
func TestCloseDay_RacingCaptures_EachRecordInOneFile(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 1000)
	const n = 16
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, body := e.capture(t, fmt.Sprintf("c%d", i), id, 10, false); status != http.StatusCreated {
				t.Errorf("capture %d: %d %s", i, status, body)
			}
		}()
		if i == n/2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if status, body := e.closeDay(t, "d1", `{}`); status != http.StatusOK {
					t.Errorf("close: %d %s", status, body)
				}
			}()
		}
	}
	wg.Wait()
	e.closeDay(t, "d2", `{}`)
	total := len(parse(t, e.file(t, today)).records) + len(parse(t, e.file(t, "2026-12-06")).records)
	if total != n {
		t.Errorf("the two files hold %d records, want %d", total, n)
	}
	var dup int
	if err := e.db.Owner.QueryRow(context.Background(), "select count(*) from (select 1 from clearing_records group by business_date, seq having count(*) > 1) d").Scan(&dup); err != nil || dup != 0 {
		t.Errorf("%d repeated record numbers (%v)", dup, err)
	}
}

func TestCapture_NeverApproved_409(t *testing.T) {
	e := newEnv(t)
	e.issuer.Handle = networksimtest.Decline("51")
	declined := e.authorized(t, "a1", 450)
	e.do(http.MethodPut, "/v1/faults", "", `{"lose_replies":true}`)
	timedOut := e.authorized(t, "a2", 450)
	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	for name, id := range map[string]string{"declined": declined, "timed out": timedOut} {
		name = strings.ReplaceAll(name, " ", "-")
		status, body := e.capture(t, "c-"+name, id, 450, true)
		if status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
			t.Errorf("capture of a %s authorization: %d %s, want 409 invalid_state", name, status, body)
		}
		if status, body := e.refund(t, "r-"+name, id, 100); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
			t.Errorf("refund of a %s authorization: %d %s, want 409 invalid_state", name, status, body)
		}
	}
	if n := e.count(t, "clearing_records"); n != 0 {
		t.Errorf("%d records queued for authorizations that were never approved", n)
	}
	if status, body := e.capture(t, "c-none", "999999999999999", 100, true); status != http.StatusNotFound || field(t, body, "error") != "not_found" {
		t.Errorf("unknown lifecycle: %d %s, want 404 not_found", status, body)
	}
}

func TestCapture_StateRules(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	if status, body := e.capture(t, "c1", id, 540, false); status != http.StatusCreated {
		t.Fatalf("a tip, 540 on 450 authorized: %d %s, want 201 on the control API", status, body)
	}
	if status, body := e.capture(t, "c2", id, 10, true); status != http.StatusCreated {
		t.Fatalf("the final capture: %d %s", status, body)
	}
	if status, body := e.capture(t, "c3", id, 10, false); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("a capture after the final one: %d %s, want 409 invalid_state", status, body)
	}
	reversed := e.authorized(t, "a2", 450)
	e.do(http.MethodPost, "/v1/reversals", "rev", `{"lifecycle_id":"`+reversed+`"}`)
	if status, body := e.capture(t, "c4", reversed, 100, true); status != http.StatusConflict || !strings.Contains(body, "reversed") {
		t.Errorf("a capture of a reversed authorization: %d %s, want 409 invalid_state", status, body)
	}
	for name, body := range map[string]string{
		"no final":      `{"lifecycle_id":"` + id + `","amount_minor":10}`,
		"zero amount":   `{"lifecycle_id":"` + id + `","amount_minor":0,"final":true}`,
		"bad lifecycle": `{"lifecycle_id":"12","amount_minor":10,"final":true}`,
	} {
		if status, got := e.do(http.MethodPost, "/v1/captures", "k-"+name, body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, status, got)
		}
	}
}

func TestCapture_Duplicate(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	idempotencytest.Duplicate(t, call201(e, "/v1/captures", "c1", captureBody(id, 450, true)))
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key, want 1", n)
	}
}

func TestCapture_Concurrent(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	idempotencytest.Concurrent(t, 8, call201(e, "/v1/captures", "c1", captureBody(id, 450, true)))
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key under 8 concurrent calls, want 1", n)
	}
}

// A takeover of a stale claim re-runs the work of a capture that may already have committed: it must not queue a second record.
func TestCapture_RerunWithTheSameSource_QueuesOnce(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	final := true
	ctx := context.Background()
	in := sim.CaptureRequest{LifecycleID: id, AmountMinor: 450, Final: &final}
	first, err := e.handler.sim.QueueCapture(ctx, "src", "", in, false)
	if err != nil {
		t.Fatal(err)
	}
	e.closeDay(t, "d1", `{}`)
	// The rerun answers for the date the record was queued on, although the open date has moved on, and does not trip over
	// the final capture it made itself.
	again, err := e.handler.sim.QueueCapture(ctx, "src", "", in, false)
	if err != nil || again != first {
		t.Fatalf("rerun: %+v, %v, want %+v", again, err, first)
	}
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records, want 1", n)
	}
}

// The same source with another body is a different request: it must not be answered with the first one's record.
func TestCapture_RerunWithTheSameSourceAndAnotherAmount_Conflicts(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	final := false
	ctx := context.Background()
	if _, err := e.handler.sim.QueueCapture(ctx, "src", "", sim.CaptureRequest{LifecycleID: id, AmountMinor: 100, Final: &final}, false); err != nil {
		t.Fatal(err)
	}
	_, err := e.handler.sim.QueueCapture(ctx, "src", "", sim.CaptureRequest{LifecycleID: id, AmountMinor: 300, Final: &final}, false)
	if !errors.Is(err, sim.ErrIdempotencyConflict) {
		t.Errorf("same source, another amount: %v, want ErrIdempotencyConflict", err)
	}
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records, want 1", n)
	}
}

func TestCloseDay_RerunWithTheSameSourceAndAnotherDate_Conflicts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.handler.sim.CloseDay(ctx, "src", nil); err != nil {
		t.Fatal(err)
	}
	other := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := e.handler.sim.CloseDay(ctx, "src", &other); !errors.Is(err, sim.ErrIdempotencyConflict) {
		t.Errorf("same source, another date: %v, want ErrIdempotencyConflict", err)
	}
}

func TestRefund_Duplicate(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	idempotencytest.Duplicate(t, call201(e, "/v1/refunds", "r1", `{"lifecycle_id":"`+id+`","amount_minor":100}`))
	if n := e.count(t, "clearing_records where kind = 'refund'"); n != 1 {
		t.Errorf("%d refunds for one key, want 1", n)
	}
}

func TestRefund_Concurrent(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	idempotencytest.Concurrent(t, 8, call201(e, "/v1/refunds", "r1", `{"lifecycle_id":"`+id+`","amount_minor":100}`))
	if n := e.count(t, "clearing_records where kind = 'refund'"); n != 1 {
		t.Errorf("%d refunds for one key under 8 concurrent calls, want 1", n)
	}
}

func TestRefund_Rules(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	if status, body := e.refund(t, "r0", id, 100); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("a refund before any capture: %d %s, want 409 invalid_state", status, body)
	}
	e.capture(t, "c1", id, 300, true)
	if status, body := e.refund(t, "r1", id, 200); status != http.StatusCreated {
		t.Fatalf("a refund within the capture: %d %s", status, body)
	}
	if status, body := e.refund(t, "r2", id, 101); status != http.StatusUnprocessableEntity || field(t, body, "error") != "amount_exceeds_limit" {
		t.Errorf("refunds past the captured amount: %d %s, want 422 amount_exceeds_limit", status, body)
	}
}

const forcePost = `{"pan":"9999420000000012","expiry":"2912","amount_minor":1200,"mcc":"5814","merchant":"CORNER COFFEE SF"}`

func TestForcePost_Duplicate(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Duplicate(t, call201(e, "/v1/force-posts", "f1", forcePost))
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key, want 1", n)
	}
}

func TestForcePost_Concurrent(t *testing.T) {
	e := newEnv(t)
	idempotencytest.Concurrent(t, 8, call201(e, "/v1/force-posts", "f1", forcePost))
	if n := e.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key under 8 concurrent calls, want 1", n)
	}
}

func TestForcePost_GetsItsOwnLifecycleID(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	status, body := e.do(http.MethodPost, "/v1/force-posts", "f1", forcePost)
	if status != http.StatusCreated {
		t.Fatalf("%d %s, want 201", status, body)
	}
	fp := field(t, body, "lifecycle_id")
	if fp == id || len(fp) != 15 {
		t.Errorf("force post lifecycle %q (authorization %q), want its own 15 digits", fp, id)
	}
	e.closeDay(t, "d1", `{}`)
	rec := parse(t, e.file(t, today)).records[0]
	if rec["lifecycle_id"] != fp || rec["kind"] != "purchase" || num(rec, "amount_minor") != 1200 || rec["merchant"] != "CORNER COFFEE SF" || rec["final"] != true {
		t.Errorf("record: %v", rec)
	}
	if _, has := rec["approval_code"]; has {
		t.Error("a force post has no approval code")
	}
	if status, body := e.do(http.MethodPost, "/v1/force-posts", "f2", strings.Replace(forcePost, `"mcc":"5814"`, `"mcc":"58"`, 1)); status != http.StatusBadRequest {
		t.Errorf("bad mcc: %d %s, want 400", status, body)
	}
}

func TestClearingFile_ServedAsCut(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 540, true) // a tip
	e.refund(t, "r1", id, 100)
	e.do(http.MethodPost, "/v1/force-posts", "f1", forcePost)
	e.closeDay(t, "d1", `{}`)

	if status, _ := e.do(http.MethodGet, "/v1/clearing-files/2026-12-06", "", ""); status != http.StatusNotFound {
		t.Errorf("a date that is not cut: %d, want 404", status)
	}
	if status, _ := e.do(http.MethodGet, "/v1/clearing-files/yesterday", "", ""); status != http.StatusBadRequest {
		t.Errorf("not a date: %d, want 400", status)
	}
	p := parse(t, e.file(t, today))
	if p.header["type"] != "header" || p.header["business_date"] != today || num(p.header, "version") != 1 || p.header["file_id"] == "" {
		t.Errorf("header: %v", p.header)
	}
	if len(p.records) != 3 {
		t.Fatalf("%d records, want 3: %s", len(p.records), p.raw)
	}
	for i, r := range p.records {
		if num(r, "seq") != int64(i+1) || r["type"] != "record" || r["currency"] != "USD" {
			t.Errorf("record %d: %v", i, r)
		}
	}
	if r := p.records[0]; r["kind"] != "purchase" || r["pan"] != "9999420000000012" || num(r, "amount_minor") != 540 || r["mcc"] != "5814" ||
		r["merchant"] != "CORNER COFFEE SF" || r["approval_code"] != "APPR01" || r["lifecycle_id"] != id {
		t.Errorf("the tip record: %v", r)
	}
	if r := p.records[1]; r["kind"] != "refund" || num(r, "amount_minor") != 100 || r["final"] != false {
		t.Errorf("the refund record: %v", r)
	}
	tr := p.trailer
	if tr["type"] != "trailer" || num(tr, "record_count") != 3 || num(tr, "purchases_minor") != 1740 || num(tr, "refunds_minor") != 100 ||
		num(tr, "interchange_minor") != 0 || num(tr, "net_minor") != 1640 || !p.hashOK() {
		t.Errorf("trailer: %v (hash ok %v)", tr, p.hashOK())
	}
	var stored string
	if err := e.db.Owner.QueryRow(context.Background(), "select sha256 from clearing_files").Scan(&stored); err != nil || stored != tr["sha256"] {
		t.Errorf("stored sha256 %q (%v), want the trailer's", stored, err)
	}
}

func TestInterchange_Switch(t *testing.T) {
	e := newEnv(t)
	if _, body := e.do(http.MethodGet, "/v1/interchange", "", ""); field(t, body, "mode") != "off" {
		t.Fatalf("the mode is %s, want off, as the test environment starts it", body)
	}
	for _, bad := range []string{`{"mode":"on"}`, `{}`, `{"mode":"flat","rate":1}`, `nope`} {
		if status, _ := e.do(http.MethodPut, "/v1/interchange", "", bad); status != http.StatusBadRequest {
			t.Errorf("PUT %s: %d, want 400", bad, status)
		}
	}
	if status, body := e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"flat"}`); status != http.StatusOK || field(t, body, "mode") != "flat" {
		t.Fatalf("PUT flat: %d %s", status, body)
	}
	id := e.authorized(t, "a1", 540)
	e.capture(t, "c1", id, 540, true)
	e.refund(t, "r1", id, 100)
	e.closeDay(t, "d1", `{}`)
	p := parse(t, e.file(t, today))
	if num(p.records[0], "interchange_minor") != 13 || num(p.records[1], "interchange_minor") != 2 {
		t.Errorf("interchange on a 540 purchase and its refund of 100: %v, want 13 and a take-back of 2", p.records)
	}
	if tr := p.trailer; num(tr, "interchange_minor") != 13-2 || num(tr, "net_minor") != 540-100-11 || !p.hashOK() {
		t.Errorf("trailer: %v", tr)
	}
	// the switch applies at the cut, not when the record was queued
	id = e.authorized(t, "a2", 100)
	e.capture(t, "c2", id, 100, true)
	e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"off"}`)
	e.closeDay(t, "d2", `{}`)
	if got := parse(t, e.file(t, "2026-12-06")).records[0]; num(got, "interchange_minor") != 0 {
		t.Errorf("a record cut while the switch is off has interchange %v", got["interchange_minor"])
	}
}

func TestInterchangeSwitch_AcceptsRules(t *testing.T) {
	e := newEnv(t)
	if status, body := e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"rules"}`); status != http.StatusOK || field(t, body, "mode") != "rules" {
		t.Fatalf("PUT rules: %d %s", status, body)
	}
	if _, body := e.do(http.MethodGet, "/v1/interchange", "", ""); field(t, body, "mode") != "rules" {
		t.Errorf("GET after PUT rules: %s", body)
	}
	if status, body := e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"tiered"}`); status != http.StatusBadRequest || !strings.Contains(body, "rules") {
		t.Errorf("an unknown mode: %d %s, want 400 naming the modes", status, body)
	}
}

// Each purchase is priced by its tier when the day is cut: a coffee tap is a small ticket, an acquirer-API payment
// over $15 is online, a force post is card present, and an agent card takes the agent rate.
func TestInterchange_RulesPricePurchasesAtTheCut(t *testing.T) {
	a := newAcq(t)
	a.do(http.MethodPut, "/v1/interchange", "", `{"mode":"rules"}`)
	tap := a.authorized(t, "a1", 540)
	a.capture(t, "c1", tap, 540, true)
	a.refund(t, "r1", tap, 100)
	online := a.authorizeOnce(t, shopID, shopKey)
	a.capture(t, "c2", online, 3500, true)
	for key, body := range map[string]string{
		"f1": `{"pan":"9999420000000012","expiry":"2912","amount_minor":3000,"mcc":"5999","merchant":"SOME SHOP"}`,
		"f2": `{"pan":"9999430000000011","expiry":"2912","amount_minor":3000,"mcc":"5999","merchant":"SOME SHOP"}`,
	} {
		if status, got := a.do(http.MethodPost, "/v1/force-posts", key, body); status != http.StatusCreated {
			t.Fatalf("force post %s: %d %s", key, status, got)
		}
	}
	a.closeDay(t, "d1", `{}`)
	p := parse(t, a.file(t, today))
	want := map[string]int64{
		tap + "/purchase":    12, // small ticket: 8.37 down to 8, + 4
		tap + "/refund":      2,  // the take-back: 100/540 of 12
		online + "/purchase": 73, // online: 57.75 up to 58, + 15
	}
	var total int64
	for _, r := range p.records {
		got := num(r, "interchange_minor")
		if r["kind"] == "refund" {
			total -= got
		} else {
			total += got
		}
		switch r["pan"] {
		case "9999430000000011":
			if got != 85 { // agent: 75 + 10
				t.Errorf("the agent card's force post: %d, want 85", got)
			}
		default:
			key := fmt.Sprint(r["lifecycle_id"], "/", r["kind"])
			w, ok := want[key]
			if !ok && r["merchant"] == "SOME SHOP" {
				w, ok = 50, true // card present: 34.5 up to 35, + 15
			}
			if !ok || got != w {
				t.Errorf("record %v: interchange %d, want %d", r, got, w)
			}
		}
	}
	if tr := p.trailer; total != 12+73+50+85-2 || num(tr, "interchange_minor") != total ||
		num(tr, "net_minor") != 540+3500+3000+3000-100-total || !p.hashOK() {
		t.Errorf("trailer %v, interchange on the lines %d", tr, total)
	}
}

// rulesOn switches interchange to the rule table: the test environment starts with it off.
func (e *env) rulesOn(t *testing.T) {
	t.Helper()
	if status, body := e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"rules"}`); status != http.StatusOK {
		t.Fatalf("PUT rules: %d %s", status, body)
	}
}

// queued returns a check that fails the test unless a capture or refund was queued.
func queued(t *testing.T) func(int, string) {
	return func(status int, body string) {
		t.Helper()
		if status != http.StatusCreated {
			t.Fatalf("queue: %d %s, want 201", status, body)
		}
	}
}

// storedInterchange is the interchange stored on a lifecycle's records, in (business date, seq) order.
func (e *env) storedInterchange(t *testing.T, lifecycle string) []int64 {
	t.Helper()
	rows, err := e.db.Owner.Query(context.Background(),
		"select interchange_minor from clearing_records where lifecycle_id = $1 order by business_date, seq", lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// A same-day capture counts for a refund after it, though its fee is only stored at the cut; one after the refund does
// not.
func TestRefund_SameDayCaptureCountsBeforeRefund(t *testing.T) {
	e := newEnv(t)
	e.rulesOn(t)
	ok := queued(t)
	tap := e.authorized(t, "a1", 540)
	ok(e.capture(t, "c1", tap, 540, true))
	ok(e.refund(t, "r1", tap, 100))
	later := e.authorized(t, "a2", 3000)
	ok(e.capture(t, "c2", later, 1000, false)) // small ticket: 15.5 up to 16, + 4
	e.closeDay(t, "d1", `{}`)
	if r := parse(t, e.file(t, today)).records[1]; r["kind"] != "refund" || num(r, "interchange_minor") != 2 {
		t.Errorf("the same-day refund of 100 of a $5.40 tap with 12: %v, want a take-back of 2", r)
	}

	ok(e.refund(t, "r2", later, 500))
	ok(e.capture(t, "c3", later, 2000, true)) // fast food: 23.8 up to 24, + 10
	ok(e.refund(t, "r3", later, 2500))
	e.closeDay(t, "d2", `{}`)
	p := parse(t, e.file(t, "2026-12-06"))
	var got []int64
	for _, r := range p.records {
		got = append(got, num(r, "interchange_minor"))
	}
	// 500/1000 of 20 is 10; then all 3000 of 54 is 54, less 10. Counting the later capture for the first refund gives 9.
	if fmt.Sprint(got) != "[10 34 44]" {
		t.Errorf("refund 500, capture 2000, refund 2500: interchange %v, want [10 34 44]", got)
	}
	if tr := p.trailer; num(tr, "purchases_minor") != 2000 || num(tr, "refunds_minor") != 3000 || num(tr, "interchange_minor") != 34-54 ||
		num(tr, "net_minor") != 2000-3000+20 || !p.hashOK() {
		t.Errorf("trailer %v (hash ok %v), want interchange -20 and net -980", tr, p.hashOK())
	}
}

func TestRefund_OnNextDayPaysBackFromPriorCapture(t *testing.T) {
	e := newEnv(t)
	e.rulesOn(t)
	ok := queued(t)
	tap := e.authorized(t, "a1", 540)
	ok(e.capture(t, "c1", tap, 540, true))
	e.closeDay(t, "d1", `{}`)

	ok(e.refund(t, "r1", tap, 100))
	if _, body := e.closeDay(t, "d2", `{}`); field(t, body, "net_minor") != "-98" {
		t.Errorf("a refund-only day's close: %s, want net -98", body)
	}
	p := parse(t, e.file(t, "2026-12-06"))
	if got := num(p.records[0], "interchange_minor"); got != 2 {
		t.Errorf("the next day's refund of 100 takes back %d, want 2", got)
	}
	if tr := p.trailer; num(tr, "purchases_minor") != 0 || num(tr, "refunds_minor") != 100 || num(tr, "interchange_minor") != -2 ||
		num(tr, "net_minor") != -98 || !p.hashOK() {
		t.Errorf("trailer %v (hash ok %v), want interchange -2 and net -98", tr, p.hashOK())
	}

	ok(e.refund(t, "r2", tap, 440))
	e.closeDay(t, "d3", `{}`)
	if got := num(parse(t, e.file(t, "2026-12-07")).records[0], "interchange_minor"); got != 10 {
		t.Errorf("the rest of the refund takes back %d, want 10 (12 in all)", got)
	}
	if got := e.storedInterchange(t, tap); fmt.Sprint(got) != "[12 2 10]" {
		t.Errorf("stored interchange %v, want [12 2 10]", got)
	}
}

// The cut stores each record's interchange once: finding one already set, it fails and rolls back rather than price it
// again.
func TestCloseDay_RecordAlreadyPriced_RollsBack(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 540)
	queued(t)(e.capture(t, "c1", id, 540, true))
	if _, err := e.db.Owner.Exec(context.Background(), "update clearing_records set interchange_minor = 7"); err != nil {
		t.Fatal(err)
	}
	if status, body := e.closeDay(t, "d1", `{}`); status != http.StatusInternalServerError {
		t.Fatalf("close over a priced record: %d %s, want 500", status, body)
	}
	if status, _ := e.do(http.MethodGet, "/v1/clearing-files/"+today, "", ""); status != http.StatusNotFound {
		t.Errorf("the failed cut left a file: %d, want 404", status)
	}
	if got := e.storedInterchange(t, id); fmt.Sprint(got) != "[7]" {
		t.Errorf("stored interchange %v, want the 7 left as it was", got)
	}
}

// A refund's take-back comes from the stored fee, whatever the mode at its cut, and a cut day is never priced again.
func TestRefund_ModeChangeLeavesCutRecordsAlone(t *testing.T) {
	e := newEnv(t)
	e.rulesOn(t)
	ok := queued(t)
	tap := e.authorized(t, "a1", 540)
	ok(e.capture(t, "c1", tap, 540, true))
	e.closeDay(t, "d1", `{}`)
	dayOne := e.file(t, today)

	if status, body := e.do(http.MethodPut, "/v1/interchange", "", `{"mode":"off"}`); status != http.StatusOK {
		t.Fatalf("PUT off: %d %s", status, body)
	}
	ok(e.refund(t, "r1", tap, 540))
	next := e.authorized(t, "a2", 540)
	ok(e.capture(t, "c2", next, 540, true))
	e.closeDay(t, "d2", `{}`)
	p := parse(t, e.file(t, "2026-12-06"))
	for _, r := range p.records {
		want := int64(0) // the new purchase is cut under off
		if r["kind"] == "refund" {
			want = 12 // all of what the purchase earned under rules
		}
		if got := num(r, "interchange_minor"); got != want {
			t.Errorf("%s of %v: interchange %d, want %d", r["kind"], r["lifecycle_id"], got, want)
		}
	}
	if tr := p.trailer; num(tr, "interchange_minor") != -12 || num(tr, "net_minor") != 12 || !p.hashOK() { // 540 − 540 + 12
		t.Errorf("trailer %v (hash ok %v), want interchange -12 and net 12", tr, p.hashOK())
	}
	if again := e.file(t, today); again != dayOne {
		t.Errorf("day one's file changed after the mode change:\n%s\nwant\n%s", again, dayOne)
	}
	if got := e.storedInterchange(t, tap); fmt.Sprint(got) != "[12 12]" {
		t.Errorf("stored interchange of the purchase and its refund %v, want [12 12]", got)
	}
}

// The entry mode is the route's: a control-API tap sends and stores 071, an acquirer-API payment 081.
func TestPresence_RoutesSendTheirEntryMode(t *testing.T) {
	a := newAcq(t)
	tap := a.authorized(t, "a1", 540)
	online := a.authorizeOnce(t, shopID, shopKey)
	var sent []string
	for _, m := range a.issuer.Messages() {
		if mti, _ := m.GetMTI(); mti == "0100" {
			de22, _ := m.GetString(22)
			sent = append(sent, de22)
		}
	}
	if len(sent) != 2 || sent[0] != "071" || sent[1] != "081" {
		t.Errorf("DE22 of the two 0100s: %v, want [071 081]", sent)
	}
	for id, want := range map[string]string{tap: "071", online: "081"} {
		var got string
		if err := a.db.Owner.QueryRow(context.Background(), "select presence from authorizations where lifecycle_id = $1", id).Scan(&got); err != nil || got != want {
			t.Errorf("stored presence of %s: %q (%v), want %q", id, got, err, want)
		}
	}
	if status, _ := a.do(http.MethodPost, "/v1/authorizations", "a2",
		`{"pan":"9999420000000012","expiry":"2912","amount_minor":540,"merchant_id":"SIMCOFFEE000001","presence":"081"}`); status != http.StatusBadRequest {
		t.Errorf("a control-API body naming its presence: %d, want 400", status)
	}
}

func TestFaults_BadControlTotal(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	e.closeDay(t, "d1", `{}`)
	good := e.file(t, today)

	if status, body := e.do(http.MethodPut, "/v1/faults", "", `{"bad_control_total":true}`); status != http.StatusOK || !strings.Contains(body, `"bad_control_total":true`) {
		t.Fatalf("PUT faults: %d %s", status, body)
	}
	if _, body := e.do(http.MethodGet, "/v1/faults", "", ""); !strings.Contains(body, `"bad_control_total":true`) || !strings.Contains(body, `"bad_checksum":false`) {
		t.Errorf("GET faults: %s", body)
	}
	bad := parse(t, e.file(t, today))
	var sum int64
	for _, r := range bad.records {
		sum += num(r, "amount_minor")
	}
	if num(bad.trailer, "purchases_minor") == sum || !bad.hashOK() {
		t.Errorf("a bad control total must differ from the records' sum (%d) with the hash still valid: %v", sum, bad.trailer)
	}

	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	if e.file(t, today) != good {
		t.Error("with the fault off, the date's file must be the correct one: the fault corrupts what is served, not what is stored")
	}
}

func TestFaults_BadChecksum(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	e.closeDay(t, "d1", `{}`)
	good := e.file(t, today)
	e.do(http.MethodPut, "/v1/faults", "", `{"bad_checksum":true}`)
	bad := parse(t, e.file(t, today))
	if bad.hashOK() || num(bad.trailer, "purchases_minor") != 450 {
		t.Errorf("a bad checksum must fail the hash and keep the totals: %v", bad.trailer)
	}
	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	if e.file(t, today) != good {
		t.Error("with the fault off, the correct file is served again")
	}
}

func TestSettlementAdvice(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	if status, _ := e.do(http.MethodGet, "/v1/settlement-advice/"+today, "", ""); status != http.StatusNotFound {
		t.Errorf("advice before the cut: %d, want 404", status)
	}
	e.closeDay(t, "d1", `{}`)
	status, body := e.do(http.MethodGet, "/v1/settlement-advice/"+today, "", "")
	var got sim.Advice
	if err := json.Unmarshal([]byte(body), &got); status != http.StatusOK || err != nil {
		t.Fatalf("%d %s (%v)", status, body, err)
	}
	if got.BusinessDate != today || got.NetMinor != 450 || got.Currency != "USD" || got.Asset != "USDC" {
		t.Errorf("advice: %+v", got)
	}
}

func TestFaults_AdviceOffset_ChangesAdviceNotFile(t *testing.T) {
	e := newEnv(t)
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	e.closeDay(t, "d1", `{}`)
	goodFile := e.file(t, today)
	advice := func() sim.Advice {
		t.Helper()
		status, body := e.do(http.MethodGet, "/v1/settlement-advice/"+today, "", "")
		var a sim.Advice
		if err := json.Unmarshal([]byte(body), &a); status != http.StatusOK || err != nil {
			t.Fatalf("%d %s (%v)", status, body, err)
		}
		return a
	}

	if status, body := e.do(http.MethodPut, "/v1/faults", "", `{"advice_offset_minor":25}`); status != http.StatusOK || !strings.Contains(body, `"advice_offset_minor":25`) {
		t.Fatalf("PUT faults: %d %s", status, body)
	}
	if got := advice().NetMinor; got != 475 {
		t.Errorf("advice net with offset 25: %d, want 475", got)
	}
	if e.file(t, today) != goodFile {
		t.Error("the offset changed the clearing file; it must change only the advice")
	}
	var stored int64
	if err := e.db.Owner.QueryRow(context.Background(), "select net_minor from clearing_files where business_date = $1", today).Scan(&stored); err != nil || stored != 450 {
		t.Errorf("stored net %d (%v), want 450", stored, err)
	}
	if _, body := e.do(http.MethodGet, "/v1/settlements/"+today, "", ""); !strings.Contains(body, `"net_minor":450`) {
		t.Errorf("the settlement check must keep the true net: %s", body)
	}

	e.do(http.MethodPut, "/v1/faults", "", `{}`)
	if got := advice().NetMinor; got != 450 {
		t.Errorf("advice net with the fault off: %d, want 450", got)
	}
}

func TestSettlements_Status(t *testing.T) {
	e := newEnv(t)
	if status, _ := e.do(http.MethodGet, "/v1/settlements/"+today, "", ""); status != http.StatusNotFound {
		t.Errorf("a date never closed: %d, want 404", status)
	}
	if status, _ := e.do(http.MethodGet, "/v1/settlements/yesterday", "", ""); status != http.StatusBadRequest {
		t.Errorf("a bad date: %d, want 400", status)
	}
	id := e.authorized(t, "a1", 450)
	e.capture(t, "c1", id, 450, true)
	e.closeDay(t, "d1", `{}`)
	status, body := e.do(http.MethodGet, "/v1/settlements/"+today, "", "")
	if status != http.StatusOK || body != `{"business_date":"2026-12-05","settled":false,"net_minor":450,"tx_hash":""}` {
		t.Errorf("closed, not paid: %d %q", status, body)
	}
	hash := "0x" + strings.Repeat("ab", 32)
	if _, err := e.db.Owner.Exec(context.Background(), `insert into settlements (tx_hash, log_index, block_number, amount_base, business_date, created_at)
		values ($1, 0, 5, 4500000, $2::date, now())`, hash, today); err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodGet, "/v1/settlements/"+today, "", "")
	if status != http.StatusOK || !strings.Contains(body, `"settled":true`) || !strings.Contains(body, hash) {
		t.Errorf("paid: %d %q", status, body)
	}
}

func TestAuthorizations_SendTheOpenBusinessDate(t *testing.T) {
	e := newEnv(t)
	e.authorized(t, "a1", 450)
	e.closeDay(t, "d1", `{}`)
	e.authorized(t, "a2", 450)
	var dates []string
	for _, m := range e.issuer.Messages() {
		if v, _ := m.GetString(15); v != "" {
			dates = append(dates, v)
		}
	}
	if fmt.Sprint(dates) != "[1205 1206]" {
		t.Errorf("DE15 of the 0100 messages: %v, want [1205 1206]", dates)
	}
	// What a retransmission would send is built from the stored row, so it carries the date the 0100 was first sent on.
	var stored string
	if err := e.db.Owner.QueryRow(context.Background(), "select to_char(business_date, 'YYYY-MM-DD') from authorizations order by lifecycle_id limit 1").Scan(&stored); err != nil || stored != today {
		t.Errorf("first authorization stored under %q (%v), want %s", stored, err, today)
	}
}

func call201(e *env, path, key, body string) func() (string, error) {
	return func() (string, error) {
		status, got := e.do(http.MethodPost, path, key, body)
		if status != http.StatusCreated {
			return "", fmt.Errorf("status %d: %s", status, got)
		}
		return got, nil
	}
}

// ---- the acquirer routes

// acquirerAuth authorizes amount for the merchant through the acquirer API and returns the lifecycle ID.
func (a *acq) acquirerAuth(t *testing.T, merchant, bearer string, amount int64) string {
	t.Helper()
	token := a.newToken(t, merchant, amount)
	status, body := a.post(t, "/v1/acquirer/authorizations", bearer, "auth-"+token[:8], authBody(token, merchant, amount))
	if status != http.StatusOK || field(t, body, "approved") != "true" {
		t.Fatalf("authorize: %d %s", status, body)
	}
	return field(t, body, "lifecycle_id")
}

func (a *acq) postCreated(t *testing.T, path, key, body string) func() (string, error) {
	return func() (string, error) {
		status, got := a.post(t, path, shopKey, key, body)
		if status != http.StatusCreated {
			return "", fmt.Errorf("status %d: %s", status, got)
		}
		return got, nil
	}
}

func TestAcquirerCapture_Duplicate(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	idempotencytest.Duplicate(t, a.postCreated(t, "/v1/acquirer/captures", "cap1", captureBody(id, 3500, true)))
	if n := a.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key, want 1", n)
	}
}

func TestAcquirerCapture_Concurrent(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	idempotencytest.Concurrent(t, 8, a.postCreated(t, "/v1/acquirer/captures", "cap1", captureBody(id, 3500, true)))
	if n := a.count(t, "clearing_records"); n != 1 {
		t.Errorf("%d records for one key under 8 concurrent calls, want 1", n)
	}
}

func TestAcquirerRefund_Duplicate(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	a.post(t, "/v1/acquirer/captures", shopKey, "cap1", captureBody(id, 3500, true))
	idempotencytest.Duplicate(t, a.postCreated(t, "/v1/acquirer/refunds", "ref1", fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":1000}`, id)))
	if n := a.count(t, "clearing_records where kind = 'refund'"); n != 1 {
		t.Errorf("%d refunds for one key, want 1", n)
	}
}

func TestAcquirerRefund_Concurrent(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	a.post(t, "/v1/acquirer/captures", shopKey, "cap1", captureBody(id, 3500, true))
	idempotencytest.Concurrent(t, 8, a.postCreated(t, "/v1/acquirer/refunds", "ref1", fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":1000}`, id)))
	if n := a.count(t, "clearing_records where kind = 'refund'"); n != 1 {
		t.Errorf("%d refunds for one key under 8 concurrent calls, want 1", n)
	}
}

func TestAcquirerCapture_Rules(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c1", captureBody(id, 1000, false))
	if status != http.StatusCreated || field(t, body, "business_date") != today || !strings.HasPrefix(field(t, body, "capture_id"), "cap_") {
		t.Fatalf("a partial capture: %d %s", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c2", captureBody(id, 2501, false)); status != http.StatusUnprocessableEntity || field(t, body, "error") != "amount_exceeds_limit" {
		t.Errorf("captures past the authorized amount: %d %s, want 422 amount_exceeds_limit", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", otherKey, "c3", captureBody(id, 100, true)); status != http.StatusNotFound {
		t.Errorf("another merchant's lifecycle: %d %s, want 404", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c4", captureBody(id, 2500, true)); status != http.StatusCreated {
		t.Errorf("the rest, final: %d %s", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c5", captureBody(id, 1, true)); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("a capture after the final one: %d %s, want 409 invalid_state", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", "", "c6", captureBody(id, 1, true)); status != http.StatusUnauthorized {
		t.Errorf("no key: %d %s, want 401", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c7", `{"lifecycle_id":"`+id+`","amount_minor":1}`); status != http.StatusBadRequest {
		t.Errorf("no final: %d %s, want 400", status, body)
	}
}

func TestAcquirerCapture_DeclinedOrReversed_409(t *testing.T) {
	a := newAcq(t)
	reversed := a.acquirerAuth(t, shopID, shopKey, 3500)
	if status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "rev1", `{"lifecycle_id":"`+reversed+`"}`); status != http.StatusOK {
		t.Fatalf("reverse: %d %s", status, body)
	}
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c1", captureBody(reversed, 100, true)); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("capture of a reversed authorization: %d %s, want 409 invalid_state", status, body)
	}
	a.issuer.Handle = networksimtest.Decline("51")
	token := a.newToken(t, shopID, 3500)
	_, body := a.post(t, "/v1/acquirer/authorizations", shopKey, "auth-d", authBody(token, shopID, 3500))
	declined := field(t, body, "lifecycle_id")
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c2", captureBody(declined, 100, true)); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("capture of a declined authorization: %d %s, want 409 invalid_state", status, body)
	}
	a.do(http.MethodPut, "/v1/faults", "", `{"lose_replies":true}`)
	token = a.newToken(t, shopID, 3500)
	_, body = a.post(t, "/v1/acquirer/authorizations", shopKey, "auth-t", authBody(token, shopID, 3500))
	timedOut := field(t, body, "lifecycle_id")
	a.do(http.MethodPut, "/v1/faults", "", `{}`)
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c3", captureBody(timedOut, 100, true)); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("capture of a timed-out authorization: %d %s, want 409 invalid_state", status, body)
	}
	if n := a.count(t, "clearing_records"); n != 0 {
		t.Errorf("%d records queued, want 0", n)
	}
}

// ADR 0050: a captured authorization is refunded, not reversed; the 0400 would release a hold whose capture is in the file.
func TestAcquirerReverse_Captured_409(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	if status, body := a.post(t, "/v1/acquirer/captures", shopKey, "c1", captureBody(id, 3500, true)); status != http.StatusCreated {
		t.Fatalf("capture: %d %s", status, body)
	}
	before := len(a.issuer.Received())
	if status, body := a.post(t, "/v1/acquirer/reversals", shopKey, "rev1", `{"lifecycle_id":"`+id+`"}`); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("reversal of a captured authorization: %d %s, want 409 invalid_state", status, body)
	}
	if after := len(a.issuer.Received()); after != before {
		t.Errorf("%d messages reached the issuer after the refused reversal, want none", after-before)
	}
	if status, body := a.post(t, "/v1/acquirer/refunds", shopKey, "r1", fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":100}`, id)); status != http.StatusCreated {
		t.Errorf("refund after the refused reversal: %d %s, want 201", status, body)
	}
}

func TestAcquirerRefund_Rules(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 3500)
	refund := func(key string, amount int64, bearer string) (int, string) {
		return a.post(t, "/v1/acquirer/refunds", bearer, key, fmt.Sprintf(`{"lifecycle_id":%q,"amount_minor":%d}`, id, amount))
	}
	if status, body := refund("r0", 100, shopKey); status != http.StatusConflict || field(t, body, "error") != "invalid_state" {
		t.Errorf("a refund before any capture: %d %s, want 409 invalid_state", status, body)
	}
	a.post(t, "/v1/acquirer/captures", shopKey, "c1", captureBody(id, 3000, true))
	status, body := refund("r1", 2000, shopKey)
	if status != http.StatusCreated || !strings.HasPrefix(field(t, body, "refund_id"), "ref_") || field(t, body, "business_date") != today {
		t.Fatalf("a refund: %d %s", status, body)
	}
	if status, body := refund("r2", 1001, shopKey); status != http.StatusUnprocessableEntity || field(t, body, "error") != "amount_exceeds_limit" {
		t.Errorf("refunds past the captured amount: %d %s, want 422 amount_exceeds_limit", status, body)
	}
	if status, _ := refund("r3", 1, otherKey); status != http.StatusNotFound {
		t.Errorf("another merchant's lifecycle: %d, want 404", status)
	}
}

// Captures that would pass the limit together are checked one after the other, so their sum can never pass it.
func TestAcquirerCapture_ConcurrentCaptures_NeverPassTheLimit(t *testing.T) {
	a := newAcq(t)
	id := a.acquirerAuth(t, shopID, shopKey, 450)
	var created atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, _ := a.post(t, "/v1/acquirer/captures", shopKey, fmt.Sprintf("c%d", i), captureBody(id, 100, false)); status == http.StatusCreated {
				created.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := created.Load(); got != 4 {
		t.Errorf("%d captures of 100 accepted on an authorization of 450, want 4", got)
	}
	var total int64
	if err := a.db.Owner.QueryRow(context.Background(), "select coalesce(sum(amount_minor), 0) from clearing_records").Scan(&total); err != nil || total != 400 {
		t.Errorf("captured %d (%v), want 400", total, err)
	}
}

func TestAcquirer_UnservedPathsAre404(t *testing.T) {
	a := newAcq(t)
	status, body := a.post(t, "/v1/acquirer/nothing", shopKey, "k", `{}`)
	if status != http.StatusNotFound || field(t, body, "error") != "not_found" {
		t.Errorf("/v1/acquirer/nothing: %d %s, want 404 not_found", status, body)
	}
}
