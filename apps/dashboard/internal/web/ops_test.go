package web_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/web"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

const (
	opsDay     = "2026-12-05"
	opsAuth    = "operator:correct horse battery"
	goodTxHash = "0x8f3a5c1e2b4d6f7a9c0e1b3d5f7a9c1e3b5d7f9a1c3e5b7d9f1a3c5e7b9d1f3a"
)

var opsAt = time.Date(2026, 12, 5, 23, 10, 0, 123456000, time.UTC)

// fakePour keeps batches by date and counts each recovery call. RetrySettlement and ResolveUnverified move the batch
// the way pour does, so its updated_at changes.
type fakePour struct {
	mu                         sync.Mutex
	batches                    map[string]*pourv1.Batch
	down                       bool
	resumes, retries, resolves int
	retryKeys, resolveKeys     []string
	records                    []*pourv1.ClearingRecord
	recordAsks                 []*pourv1.ListClearingRecordsRequest
	closeNominals              []time.Time
	schedule                   *pourv1.GetCloseScheduleResponse // nil answers Unavailable
}

func (p *fakePour) ListClearingRecords(_ context.Context, in *pourv1.ListClearingRecordsRequest, _ ...grpc.CallOption) (*pourv1.ListClearingRecordsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recordAsks = append(p.recordAsks, in)
	out := &pourv1.ListClearingRecordsResponse{}
	for _, r := range p.records {
		if r.GetLifecycleId() == in.GetLifecycleId() {
			out.Records = append(out.Records, r)
		}
	}
	return out, nil
}

func (p *fakePour) set(b *pourv1.Batch) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batches[b.GetBusinessDate()] = b
}

func (p *fakePour) batch(date string) (*pourv1.Batch, error) {
	if p.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	b, ok := p.batches[date]
	if !ok {
		return nil, status.Error(codes.NotFound, "no batch for this business date")
	}
	return proto.CloneOf(b), nil
}

func (p *fakePour) ListBatches(_ context.Context, in *pourv1.ListBatchesRequest, _ ...grpc.CallOption) (*pourv1.ListBatchesResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	from, errFrom := time.Parse(time.DateOnly, in.GetFrom())
	to, errTo := time.Parse(time.DateOnly, in.GetTo())
	if errFrom != nil || errTo != nil || to.Before(from) || to.Sub(from) > 366*24*time.Hour {
		return nil, status.Error(codes.InvalidArgument, "the range pour accepts is at most 366 days, from before to")
	}
	out := &pourv1.ListBatchesResponse{}
	for d, b := range p.batches {
		if d >= in.GetFrom() && d <= in.GetTo() {
			out.Batches = append(out.Batches, proto.CloneOf(b))
		}
	}
	slices.SortFunc(out.Batches, func(a, b *pourv1.Batch) int { return cmp.Compare(b.GetBusinessDate(), a.GetBusinessDate()) })
	return out, nil
}

func (p *fakePour) GetBatch(_ context.Context, in *pourv1.GetBatchRequest, _ ...grpc.CallOption) (*pourv1.GetBatchResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, err := p.batch(in.GetBusinessDate())
	return &pourv1.GetBatchResponse{Batch: b}, err
}

func (p *fakePour) ResumeDay(_ context.Context, in *pourv1.ResumeDayRequest, _ ...grpc.CallOption) (*pourv1.ResumeDayResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumes++
	b, err := p.batch(in.GetBusinessDate())
	return &pourv1.ResumeDayResponse{Batch: b}, err
}

func (p *fakePour) RetrySettlement(_ context.Context, in *pourv1.RetrySettlementRequest, _ ...grpc.CallOption) (*pourv1.RetrySettlementResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retries++
	p.retryKeys = append(p.retryKeys, in.GetIdempotencyKey())
	b := p.batches[in.GetBusinessDate()]
	b.Status, b.BlockReason, b.TransferIntentKey = "settling", "", "settlement:"+in.GetBusinessDate()+":2"
	b.UpdatedAt = timestamppb.New(b.GetUpdatedAt().AsTime().Add(time.Second))
	return &pourv1.RetrySettlementResponse{Batch: proto.CloneOf(b)}, nil
}

func (p *fakePour) ResolveUnverified(_ context.Context, in *pourv1.ResolveUnverifiedRequest, _ ...grpc.CallOption) (*pourv1.ResolveUnverifiedResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resolves++
	p.resolveKeys = append(p.resolveKeys, in.GetIdempotencyKey())
	b := p.batches[in.GetBusinessDate()]
	b.BlockReason = "transfer_cancelled"
	b.UpdatedAt = timestamppb.New(b.GetUpdatedAt().AsTime().Add(time.Second))
	return &pourv1.ResolveUnverifiedResponse{Batch: proto.CloneOf(b), TransferStatus: "cancelled", CancelIntentKey: "cancel:" + b.GetTransferIntentKey()}, nil
}

func (p *fakePour) counts() (resumes, retries, resolves int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resumes, p.retries, p.resolves
}

type fakeLedger struct {
	trial *ledgerv1.TrialBalanceResponse
	holds []*ledgerv1.Hold
	asked []*ledgerv1.ListHoldsRequest
	// endless answers every page with a next page token.
	endless bool
}

func (l *fakeLedger) TrialBalance(context.Context, *ledgerv1.TrialBalanceRequest, ...grpc.CallOption) (*ledgerv1.TrialBalanceResponse, error) {
	return l.trial, nil
}

func (l *fakeLedger) ListHolds(_ context.Context, in *ledgerv1.ListHoldsRequest, _ ...grpc.CallOption) (*ledgerv1.ListHoldsResponse, error) {
	l.asked = append(l.asked, in)
	var out []*ledgerv1.Hold
	for _, h := range l.holds {
		if in.GetLifecycleId() != "" && h.GetLifecycleId() != in.GetLifecycleId() {
			continue
		}
		if in.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_UNSPECIFIED || h.GetStatus() == in.GetStatus() {
			out = append(out, h)
		}
	}
	res := &ledgerv1.ListHoldsResponse{Holds: out}
	if l.endless {
		res.NextPageToken = "more"
	}
	return res, nil
}

// fakeRecon resolves an exception once per idempotency key, as recon does.
type fakeRecon struct {
	mu         sync.Mutex
	exceptions []*reconv1.Exception
	resolved   map[string]string // note by key
	runs       map[string]*reconv1.ReconRun
}

func (r *fakeRecon) GetRun(_ context.Context, in *reconv1.GetRunRequest, _ ...grpc.CallOption) (*reconv1.GetRunResponse, error) {
	run, ok := r.runs[in.GetBusinessDate()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no run for this business date")
	}
	return &reconv1.GetRunResponse{Run: run}, nil
}

func (r *fakeRecon) ListExceptions(_ context.Context, in *reconv1.ListExceptionsRequest, _ ...grpc.CallOption) (*reconv1.ListExceptionsResponse, error) {
	out := &reconv1.ListExceptionsResponse{}
	for _, e := range r.exceptions {
		if (in.GetStatus() == "" || e.GetStatus() == in.GetStatus()) &&
			(in.GetLifecycleId() == "" || strings.Contains(e.GetDetail(), in.GetLifecycleId())) {
			out.Exceptions = append(out.Exceptions, e)
		}
	}
	return out, nil
}

func (r *fakeRecon) ResolveException(_ context.Context, in *reconv1.ResolveExceptionRequest, _ ...grpc.CallOption) (*reconv1.ResolveExceptionResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, seen := r.resolved[in.GetIdempotencyKey()]; !seen {
		r.resolved[in.GetIdempotencyKey()] = in.GetNote()
	}
	return &reconv1.ResolveExceptionResponse{Exception: &reconv1.Exception{Id: in.GetId(), Status: "resolved", Note: r.resolved[in.GetIdempotencyKey()]}}, nil
}

type opsRig struct {
	t       *testing.T
	pour    *fakePour
	ledger  *fakeLedger
	recon   *fakeRecon
	network *fakeNetwork
	auth    string
	now     time.Time
	web     http.Handler
}

func newOpsRig(t *testing.T, auth, explorer string) *opsRig {
	t.Helper()
	g := &opsRig{t: t, auth: auth, now: testNow,
		pour:    &fakePour{batches: map[string]*pourv1.Batch{}},
		ledger:  &fakeLedger{trial: &ledgerv1.TrialBalanceResponse{}},
		recon:   &fakeRecon{resolved: map[string]string{}, runs: map[string]*reconv1.ReconRun{}},
		network: &fakeNetwork{payouts: map[string][]ops.Payout{}},
	}
	h, err := web.New(web.Deps{
		AccountsURL: "http://127.0.0.1:8090", BankSimURL: "http://127.0.0.1:9161", Now: func() time.Time { return g.now },
		Ops: &ops.Clients{Ledger: g.ledger, Pour: g.pour, Recon: g.recon, Network: g.network}, OpsAuth: auth, ExplorerURL: explorer,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.web = h
	return g
}

func (g *opsRig) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if user, pass, ok := strings.Cut(g.auth, ":"); ok {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	g.web.ServeHTTP(rec, req)
	return rec
}

func blocked(reason string) *pourv1.Batch {
	return &pourv1.Batch{BusinessDate: opsDay, Status: "blocked", BlockReason: reason, NetMinor: 123_456,
		TransferIntentKey: "settlement:" + opsDay, TxHash: goodTxHash, UpdatedAt: timestamppb.New(opsAt)}
}

func dayForm(at time.Time, confirm bool, note string) url.Values {
	f := url.Values{"date": {opsDay}, "at": {strconv.FormatInt(at.UnixMicro(), 10)}}
	if confirm {
		f.Set("confirm", "yes")
	}
	if note != "" {
		f.Set("note", note)
	}
	return f
}

var outcome = regexp.MustCompile(`<p id="outcome"[^>]*>([^<]*)</p>`)

// click confirms one day action as the confirm step's form posts it, and names the outcome the page shows.
func (g *opsRig) click(action, note string) func() (string, error) {
	return func() (string, error) {
		rec := g.do("POST", "/ops/days/"+action, dayForm(opsAt, true, note))
		m := outcome.FindStringSubmatch(rec.Body.String())
		if rec.Code != http.StatusOK || m == nil {
			return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
		}
		return html.UnescapeString(m[1]), nil
	}
}

var opsPages = []string{"/ops/days", "/ops/money", "/ops/exceptions", "/ops/timeline"}

func TestOps_BasicAuthRequired_WhenConfigured(t *testing.T) {
	g := newOpsRig(t, opsAuth, "")
	g.pour.set(blocked("liquidity_shortfall"))
	anonymous := *g
	anonymous.auth = ""
	for _, p := range opsPages {
		rec := anonymous.do("GET", p, nil)
		if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ") {
			t.Errorf("GET %s without credentials: %d %q, want 401 with a Basic challenge", p, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if rec := g.do("GET", p, nil); rec.Code != http.StatusOK {
			t.Errorf("GET %s with the credentials: %d, want 200", p, rec.Code)
		}
	}
	if rec := anonymous.do("POST", "/ops/days/resume", dayForm(opsAt, true, "")); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST resume without credentials: %d, want 401", rec.Code)
	}
	if r, _, _ := g.pour.counts(); r != 0 {
		t.Errorf("%d resumes reached pour without credentials", r)
	}
	if rec := anonymous.do("GET", "/login", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /login: %d, want 200; basic auth covers /ops only", rec.Code)
	}
}

func TestOps_NoAuthConfigured_PagesAreOpen(t *testing.T) {
	g := newOpsRig(t, "", "")
	for _, p := range opsPages {
		if rec := g.do("GET", p, nil); rec.Code != http.StatusOK {
			t.Errorf("GET %s: %d, want 200 with ops auth empty", p, rec.Code)
		}
	}
}

// The comparison hashes both sides and compares the hashes in constant time, so neither a near miss nor a length
// difference gets through.
func TestOps_BasicAuthConstantTimeCompare(t *testing.T) {
	g := newOpsRig(t, opsAuth, "")
	for _, cred := range []string{
		"operator:correct horse battery!", "operator:correct horse batter", "operator:", "operato:correct horse battery",
		"operator2:correct horse battery", ":correct horse battery", "OPERATOR:correct horse battery", ":",
	} {
		try := *g
		try.auth = cred
		if rec := try.do("GET", "/ops/days", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("credentials %q: %d, want 401", cred, rec.Code)
		}
	}
}

func TestNew_RejectsOpsAuthWithoutAPassword(t *testing.T) {
	for _, auth := range []string{"operator", "operator:", ":password"} {
		_, err := web.New(web.Deps{AccountsURL: "http://127.0.0.1:8090", BankSimURL: "http://127.0.0.1:9161", Ops: &ops.Clients{}, OpsAuth: auth})
		if err == nil {
			t.Errorf("ops auth %q accepted, want an error rather than a weak or open ops view", auth)
		}
	}
}

func TestOps_ConfirmStep_CallsNothingUntilConfirmed(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_failed"))
	for _, action := range []string{"resume", "retry", "resolve-unverified"} {
		rec := g.do("POST", "/ops/days/"+action, dayForm(opsAt, false, ""))
		mustContain(t, rec.Body.String(), `name="confirm" value="yes"`, `action="/ops/days/`+action+`"`, "Cancel")
	}
	if r, rt, rs := g.pour.counts(); r+rt+rs != 0 {
		t.Fatalf("pour got %d resumes, %d retries, %d resolves before any confirm, want none", r, rt, rs)
	}
}

func TestOps_ResumeDay_DoubleClick_OneEffect(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("liquidity_shortfall"))
	idempotencytest.Duplicate(t, g.click("resume", ""))
	if r, _, _ := g.pour.counts(); r != 1 {
		t.Fatalf("%d ResumeDay calls for one double click, want 1", r)
	}
}

func TestOps_ResumeDay_Concurrent_OneEffect(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("liquidity_shortfall"))
	idempotencytest.Concurrent(t, 8, g.click("resume", ""))
	if r, _, _ := g.pour.counts(); r != 1 {
		t.Fatalf("%d ResumeDay calls for 8 clicks at once, want 1", r)
	}
}

// Pour writes a re-blocked batch only when its state changes, so a resumed day that blocks again for the same reason
// keeps its updated_at and the next Resume carries the same key. Once the double-click window has passed, it must
// still reach pour rather than replay the old "Resume sent".
func TestOps_ResumeDay_AgainAfterTheWindow_ReachesPour(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("liquidity_shortfall"))
	if _, err := g.click("resume", "")(); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(ops.OnceKeep)
	if _, err := g.click("resume", "")(); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := g.pour.counts(); r != 2 {
		t.Fatalf("%d ResumeDay calls for two deliberate Resumes %s apart, want 2", r, ops.OnceKeep)
	}
}

func TestOps_RetrySettlement_NoteTooLong_SendsNothing(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_failed"))
	rec := g.do("POST", "/ops/days/retry", dayForm(opsAt, true, strings.Repeat("é", 501)))
	mustContain(t, rec.Body.String(), `name="confirm" value="yes"`, `role="alert"`, "500 characters")
	if _, n, _ := g.pour.counts(); n != 0 {
		t.Fatalf("%d RetrySettlement calls with a 501-character note, want 0", n)
	}
	if _, err := g.click("retry", strings.Repeat("é", 500))(); err != nil {
		t.Fatalf("a 500-character note: %v", err)
	}
}

func TestOps_RetrySettlement_Duplicate(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_failed"))
	idempotencytest.Duplicate(t, g.click("retry", "the transfer reverted"))
	if _, n, _ := g.pour.counts(); n != 1 || g.pour.retryKeys[0] != "retry:"+opsDay+":2" {
		t.Fatalf("%d RetrySettlement calls with keys %v, want one with retry:%s:2", n, g.pour.retryKeys, opsDay)
	}
}

func TestOps_RetrySettlement_Concurrent(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_cancelled"))
	idempotencytest.Concurrent(t, 8, g.click("retry", "the transfer was cancelled"))
	if _, n, _ := g.pour.counts(); n != 1 {
		t.Fatalf("%d RetrySettlement calls for 8 clicks at once, want 1", n)
	}
}

func TestOps_RetrySettlement_NoteRequired(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_failed"))
	rec := g.do("POST", "/ops/days/retry", dayForm(opsAt, true, "  "))
	mustContain(t, rec.Body.String(), `name="confirm" value="yes"`, `role="alert"`)
	if _, n, _ := g.pour.counts(); n != 0 {
		t.Fatalf("%d RetrySettlement calls without a note, want 0", n)
	}
}

func TestOps_ResolveUnverified_Duplicate(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_unverified"))
	const note = "no receipt on the explorer"
	idempotencytest.Duplicate(t, g.click("resolve-unverified", note))
	sum := sha256.Sum256([]byte(note))
	if _, _, n := g.pour.counts(); n != 1 || g.pour.resolveKeys[0] != "resolve-unverified:"+opsDay+":"+hex.EncodeToString(sum[:]) {
		t.Fatalf("%d ResolveUnverified calls with keys %v, want one keyed by the note's hash", n, g.pour.resolveKeys)
	}
}

func TestOps_ResolveUnverified_Concurrent(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("transfer_unverified"))
	idempotencytest.Concurrent(t, 8, g.click("resolve-unverified", "no receipt on the explorer"))
	if _, _, n := g.pour.counts(); n != 1 {
		t.Fatalf("%d ResolveUnverified calls for 8 clicks at once, want 1", n)
	}
}

func TestOps_ClickOnAChangedDay_SendsNothing(t *testing.T) {
	g := newOpsRig(t, "", "")
	b := blocked("liquidity_shortfall")
	b.UpdatedAt = timestamppb.New(opsAt.Add(time.Microsecond))
	g.pour.set(b)
	rec := g.do("POST", "/ops/days/resume", dayForm(opsAt, true, ""))
	mustContain(t, rec.Body.String(), "changed since", `role="alert"`)
	if r, _, _ := g.pour.counts(); r != 0 {
		t.Fatalf("%d ResumeDay calls from a page drawn before the day changed, want 0", r)
	}
}

func TestOps_PourDown_ShowsANoticeAndTheClickCanBeSentAgain(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.pour.set(blocked("liquidity_shortfall"))
	g.pour.down = true
	mustContain(t, g.do("GET", "/ops/days", nil).Body.String(), "pour is not reachable")
	mustContain(t, g.do("POST", "/ops/days/resume", dayForm(opsAt, true, "")).Body.String(), "pour is not reachable")
	g.pour.down = false
	if _, err := g.click("resume", "")(); err != nil {
		t.Fatalf("the same click after pour is back: %v", err)
	}
}

func TestOps_Days_ShowEachBlockedDayItsWayOut(t *testing.T) {
	g := newOpsRig(t, "", "")
	for i, tc := range []struct{ status, reason string }{
		{"blocked", "liquidity_shortfall"}, {"blocked", "transfer_failed"}, {"blocked", "transfer_unverified"},
		{"blocked", "bad_file"}, {"settled", ""},
	} {
		b := blocked(tc.reason)
		b.BusinessDate, b.Status = fmt.Sprintf("2026-12-0%d", i+1), tc.status
		g.pour.set(b)
	}
	body := g.do("GET", "/ops/days", nil).Body.String()
	for date, want := range map[string][]string{
		"2026-12-01": {"resume"}, "2026-12-02": {"resume", "retry"}, "2026-12-03": {"resume", "resolve-unverified"},
		"2026-12-04": nil, "2026-12-05": nil,
	} {
		for _, action := range []string{"resume", "retry", "resolve-unverified"} {
			id := `id="` + action + `-` + date + `"`
			if got := strings.Contains(body, id); got != slices.Contains(want, action) {
				t.Errorf("%s: %s button shown = %v, want %v", date, action, got, !got)
			}
		}
	}
	before(t, body, "2026-12-05", "2026-12-01")
}

// Each Close the day now moves network-sim's business date one day on, so a second close in a day is dated tomorrow.
func TestOps_Days_ListTheNewestDatesIncludingFutureDatedCloses(t *testing.T) {
	g := newOpsRig(t, "", "")
	day := func(offset int) string { return testNow.AddDate(0, 0, offset).Format(time.DateOnly) }
	for offset := -29; offset <= 2; offset++ {
		b := blocked("")
		b.BusinessDate, b.Status = day(offset), "settled"
		g.pour.set(b)
	}
	body := g.do("GET", "/ops/days", nil).Body.String()
	mustContain(t, body, `id="day-`+day(2)+`"`)
	mustContain(t, body, `id="day-`+day(1)+`"`)
	before(t, body, `id="day-`+day(2)+`"`, `id="day-`+day(0)+`"`)
	for _, gone := range []string{day(-29), day(-28)} {
		if strings.Contains(body, `id="day-`+gone+`"`) {
			t.Errorf("%s shown; want only the newest 30 dates", gone)
		}
	}
	mustContain(t, body, `id="day-`+day(-27)+`"`)
}

func TestOps_Days_LinkTheHashToTheExplorerWhenSet(t *testing.T) {
	g := newOpsRig(t, "", "https://explorer.example/")
	g.pour.set(blocked("liquidity_shortfall"))
	mustContain(t, g.do("GET", "/ops/days", nil).Body.String(), `href="https://explorer.example/tx/`+goodTxHash+`"`)

	g = newOpsRig(t, "", "")
	g.pour.set(blocked("liquidity_shortfall"))
	body := g.do("GET", "/ops/days", nil).Body.String()
	mustContain(t, body, goodTxHash)
	if strings.Contains(body, "/tx/") {
		t.Error("with no explorer URL the hash must be text, not a link")
	}
}

func TestOps_Days_OddHashIsNeverALink(t *testing.T) {
	g := newOpsRig(t, "", "https://explorer.example")
	b := blocked("liquidity_shortfall")
	b.TxHash = "0x12\"><script>"
	g.pour.set(b)
	body := g.do("GET", "/ops/days", nil).Body.String()
	if strings.Contains(body, "/tx/") || strings.Contains(body, "<script>") {
		t.Errorf("a hash that is not 32 bytes of hex was linked or not escaped:\n%s", body)
	}
}

func TestNew_RejectsABadExplorerURL(t *testing.T) {
	for _, u := range []string{"javascript:alert(1)", "explorer.example", "ftp://explorer.example"} {
		if _, err := web.New(web.Deps{AccountsURL: "http://127.0.0.1:8090", BankSimURL: "http://127.0.0.1:9161", Ops: &ops.Clients{}, ExplorerURL: u}); err == nil {
			t.Errorf("explorer URL %q accepted", u)
		}
	}
}

func TestOps_Money_ShowsTheTrialBalanceAndHoldAging(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.ledger.trial = &ledgerv1.TrialBalanceResponse{DebitNormalMinor: 500_00, CreditNormalMinor: 500_00, Balanced: true, Accounts: []*ledgerv1.Balance{
		{AccountCode: "treasury_usdc", Currency: "USD", PostedMinor: 500_00, AvailableMinor: 500_00},
		{AccountCode: "customer:a", Currency: "USD", PostedMinor: 300_00, HeldMinor: 25_00, AvailableMinor: 275_00},
		{AccountCode: "customer:b", Currency: "USD", PostedMinor: 200_00, AvailableMinor: 200_00},
	}}
	active := ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE
	g.ledger.holds = []*ledgerv1.Hold{
		{Id: "h1", HeldMinor: 10_00, Status: active, CreatedAt: timestamppb.New(testNow.Add(-10 * time.Minute))},
		{Id: "h2", HeldMinor: 15_00, Status: active, CreatedAt: timestamppb.New(testNow.Add(-3 * 24 * time.Hour))},
		{Id: "h3", HeldMinor: 99_00, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED, CreatedAt: timestamppb.New(testNow.Add(-10 * 24 * time.Hour))},
	}
	body := g.do("GET", "/ops/money", nil).Body.String()
	mustContain(t, body, "Balanced", "$500.00", "treasury_usdc", "customer:* (2 accounts)", "$25.00", "Under 1 hour", "1 to 7 days", "$10.00", "$15.00")
	if strings.Contains(body, "$99.00") {
		t.Error("a captured hold was counted in the hold aging")
	}
	if strings.Contains(body, "customer:a") {
		t.Error("customer accounts are listed one by one; the page sums them")
	}
}

func TestOps_Money_SaysWhenTheHoldAgingWasCut(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.ledger.endless = true
	body := g.do("GET", "/ops/money", nil).Body.String()
	mustContain(t, body, "Counted the oldest 1000 active holds only.")
	if len(g.ledger.asked) != 5 {
		t.Fatalf("%d ListHolds pages read, want the 5-page bound", len(g.ledger.asked))
	}
	g = newOpsRig(t, "", "")
	if strings.Contains(g.do("GET", "/ops/money", nil).Body.String(), "Counted the oldest") {
		t.Error("the cut footer shows when every hold was read")
	}
}

func TestOps_Timeline_ListsTheNewestPaymentsWithTheirStage(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.ledger.holds = []*ledgerv1.Hold{
		{Id: "h2", LifecycleId: "lc-new", AuthorizedMinor: 42_00, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE,
			CreatedAt: timestamppb.New(testNow.Add(-time.Minute)), UpdatedAt: timestamppb.New(testNow.Add(-time.Minute))},
		{Id: "h1", LifecycleId: "lc-old", AuthorizedMinor: 17_50, CapturedMinor: 17_50, Status: ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED,
			CreatedAt: timestamppb.New(testNow.Add(-2 * time.Hour)), UpdatedAt: timestamppb.New(testNow.Add(-time.Hour))},
	}
	body := g.do("GET", "/ops/timeline", nil).Body.String()
	mustContain(t, body, "lc-new", "Authorized", "$42.00", "lc-old", "Captured", "$17.50")
	before(t, body, "lc-new", "lc-old")
	if len(g.ledger.asked) != 1 || !g.ledger.asked[0].GetNewestFirst() {
		t.Fatalf("ListHolds asked %v, want one newest-first page", g.ledger.asked)
	}
}

// stagesOf reads the done flags of one payment's row, in page order, from the chips after its lifecycle ID.
var stageChip = regexp.MustCompile(`<li class="chip" data-done="(true|false)">(?:✓ )?([A-Za-z]+)</li>`)

func stagesOf(t *testing.T, body, lifecycle, next string) string {
	t.Helper()
	i := strings.Index(body, lifecycle)
	if i < 0 {
		t.Fatalf("no row for %s in: %s", lifecycle, body)
	}
	seg := body[i:]
	if j := strings.Index(seg, next); next != "" && j > 0 {
		seg = seg[:j]
	}
	var out []string
	for _, m := range stageChip.FindAllStringSubmatch(seg, -1) {
		if m[1] == "true" {
			out = append(out, m[2])
		}
	}
	return strings.Join(out, ",")
}

func TestTimeline_ShowsFiveStagesFromStoredRows(t *testing.T) {
	g := newOpsRig(t, "", "")
	captured := ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED
	at := timestamppb.New(testNow.Add(-time.Hour))
	hold := func(lc string, st ledgerv1.HoldStatus) *ledgerv1.Hold {
		return &ledgerv1.Hold{Id: "h-" + lc, LifecycleId: lc, Status: st, CreatedAt: at, UpdatedAt: at}
	}
	posted := func(lc, date, status string) *pourv1.ClearingRecord {
		return &pourv1.ClearingRecord{FileId: "f", Seq: 1, LifecycleId: lc, Kind: "purchase", Status: status, BusinessDate: date}
	}
	g.ledger.holds = []*ledgerv1.Hold{
		hold("lc-all", captured), hold("lc-flagged", captured), hold("lc-unsettled", captured), hold("lc-unposted", captured),
		hold("lc-uncleared", captured), hold("lc-authorized", ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE), hold("lc-reversed", ledgerv1.HoldStatus_HOLD_STATUS_REVERSED),
		hold("lc-split", ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE), hold("lc-late", ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED),
	}
	g.pour.records = []*pourv1.ClearingRecord{
		posted("lc-all", opsDay, "posted"), posted("lc-flagged", opsDay, "posted"), posted("lc-unsettled", "2026-12-06", "posted"),
		posted("lc-unposted", opsDay, "unknown_card"), posted("lc-split", "2026-12-06", "posted"), posted("lc-late", "2026-12-06", "posted"),
	}
	g.pour.set(&pourv1.Batch{BusinessDate: opsDay, Status: "settled"})
	g.pour.set(&pourv1.Batch{BusinessDate: "2026-12-06", Status: "computed"})
	g.recon.runs[opsDay] = &reconv1.ReconRun{BusinessDate: opsDay, RunNo: 1}
	g.recon.exceptions = []*reconv1.Exception{
		{Id: "ex-1", BusinessDate: opsDay, Type: "unmatched_clearing", Ref: "f:1", Detail: "lifecycle lc-flagged: no ledger transaction", Status: "open"},
		{Id: "ex-2", BusinessDate: opsDay, Type: "unmatched_clearing", Ref: "f:2", Detail: "lifecycle lc-all: fixed", Status: "resolved"},
	}

	body := g.do("GET", "/ops/timeline", nil).Body.String()
	order := []string{"lc-all", "lc-flagged", "lc-unsettled", "lc-unposted", "lc-uncleared", "lc-authorized", "lc-reversed", "lc-split", "lc-late", ""}
	for i, want := range map[string]string{
		"lc-all":        "Authorized,Captured,Cleared,Settled,Reconciled",
		"lc-flagged":    "Authorized,Captured,Cleared,Settled",
		"lc-unsettled":  "Authorized,Captured,Cleared",
		"lc-unposted":   "Authorized,Captured",
		"lc-uncleared":  "Authorized,Captured",
		"lc-authorized": "Authorized",
		"lc-reversed":   "Authorized",
		// A split shipment clears while its hold is active, and a late clearing posts against an expired hold.
		"lc-split": "Authorized,Cleared",
		"lc-late":  "Authorized,Cleared",
	} {
		next := order[slices.Index(order, i)+1]
		if got := stagesOf(t, body, i, next); got != want {
			t.Errorf("%s reached %q, want %q", i, got, want)
		}
	}
	mustContain(t, body, "Reversed")
	if strings.Contains(body, "Expired") {
		t.Error("a payment that cleared late is shown as Expired, not as what it reached")
	}
	if n := len(g.pour.recordAsks); n != len(g.ledger.holds) {
		t.Errorf("pour asked %d times, want once per payment (%d)", n, len(g.ledger.holds))
	}
}

func TestOps_Exceptions_ListOpenOnesAndEscapeTheirText(t *testing.T) {
	g := newOpsRig(t, "", "")
	g.recon.exceptions = []*reconv1.Exception{
		{Id: "ex-1", BusinessDate: opsDay, Type: "transfer_failed", Ref: "settlement:" + opsDay, Detail: "<script>alert(1)</script>", Status: "open", OpenedAt: timestamppb.New(testNow)},
		{Id: "ex-2", BusinessDate: opsDay, Type: "asset_break", Status: "resolved", Note: "fixed", OpenedAt: timestamppb.New(testNow)},
	}
	body := g.do("GET", "/ops/exceptions", nil).Body.String()
	mustContain(t, body, "transfer_failed", "&lt;script&gt;", `value="ex-1"`)
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "asset_break") {
		t.Errorf("the open list shows a resolved exception or unescaped text:\n%s", body)
	}
	mustContain(t, g.do("GET", "/ops/exceptions?status=resolved", nil).Body.String(), "asset_break", "fixed")
}

func TestOps_ResolveException_NoteRequired(t *testing.T) {
	g := newOpsRig(t, "", "")
	rec := g.do("POST", "/ops/exceptions/resolve", url.Values{"id": {"ex-1"}, "note": {"   "}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("resolve without a note: %d, want 400", rec.Code)
	}
	if len(g.recon.resolved) != 0 {
		t.Fatalf("recon resolved %v without a note", g.recon.resolved)
	}
}

func TestOps_ResolveException_NoteTooLong(t *testing.T) {
	g := newOpsRig(t, "", "")
	rec := g.do("POST", "/ops/exceptions/resolve", url.Values{"id": {"ex-1"}, "note": {strings.Repeat("x", 501)}})
	if rec.Code != http.StatusBadRequest || len(g.recon.resolved) != 0 {
		t.Fatalf("resolve with a 501-character note: %d, recon keys %v; want 400 and nothing resolved", rec.Code, g.recon.resolved)
	}
}

func (g *opsRig) resolveException() (string, error) {
	rec := g.do("POST", "/ops/exceptions/resolve", url.Values{"id": {"ex-1"}, "note": {"paid by hand"}})
	m := outcome.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		return "", fmt.Errorf("got %d: %s", rec.Code, rec.Body.String())
	}
	return m[1], nil
}

func TestOps_ResolveException_Duplicate(t *testing.T) {
	g := newOpsRig(t, "", "")
	idempotencytest.Duplicate(t, g.resolveException)
	sum := sha256.Sum256([]byte("paid by hand"))
	if _, ok := g.recon.resolved["resolve:ex-1:"+hex.EncodeToString(sum[:])]; !ok || len(g.recon.resolved) != 1 {
		t.Fatalf("recon keys %v, want one resolve:ex-1:<note hash>", g.recon.resolved)
	}
}

func TestOps_ResolveException_Concurrent(t *testing.T) {
	g := newOpsRig(t, "", "")
	idempotencytest.Concurrent(t, 8, g.resolveException)
	if len(g.recon.resolved) != 1 {
		t.Fatalf("recon keys %v, want one", g.recon.resolved)
	}
}

func TestOps_Pages_SendSecurityHeaders(t *testing.T) {
	g := newOpsRig(t, "", "")
	for _, p := range opsPages {
		if csp := g.do("GET", p, nil).Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("GET %s: CSP %q", p, csp)
		}
	}
}

func TestOps_NoClients_NoOpsPages(t *testing.T) {
	h, err := web.New(web.Deps{AccountsURL: "http://127.0.0.1:8090", BankSimURL: "http://127.0.0.1:9161"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/ops/days", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /ops/days with no ops clients: %d, want 404", rec.Code)
	}
}
