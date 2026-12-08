//go:build integration

package service_test

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/recontest"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/service"
)

func TestMain(m *testing.M) { os.Exit(recontest.Main(m)) }

const (
	date       = "2026-12-05"
	settleAddr = "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65"
)

type env struct {
	t        *testing.T
	db       *recontest.DB
	ledger   *recontest.FakeLedger
	pour     *recontest.FakePour
	treasury *recontest.FakeTreasury
	sim      *recontest.NetworkSim
	bank     *recontest.BankSim
	svc      *service.Service
}

// newEnv sets up a clean settled day: a purchase of 5.40 (0.10 interchange) and a refund of 1.00, both posted, a net
// of 4.30 paid by one confirmed transfer to the advice's address, 40.00 left in treasury and a deposit of
// 10.004999 USDC credited as 10.00 and swept, leaving 4999 base units of dust on its address. The bank holds nothing.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, db: recontest.New(t), ledger: recontest.NewFakeLedger(), pour: recontest.NewFakePour(),
		treasury: recontest.NewFakeTreasury(), sim: recontest.StartNetworkSim(t), bank: recontest.StartBankSim(t)}
	e.pour.Set(&pourv1.Batch{BusinessDate: date, Status: "settled", FileId: "f", RecordCount: 2, NetMinor: 430, AdviceNetMinor: 430,
		TransferIntentKey: "settlement:" + date, TxHash: "0xabc"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 1, Kind: "purchase", AmountMinor: 540, InterchangeMinor: 10, Status: "posted", LedgerTransactionId: "tx1"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 2, Kind: "refund", AmountMinor: 100, Status: "posted", LedgerTransactionId: "tx2"},
	)
	e.ledger.AddNetworkPayable(&ledgerv1.Transaction{Id: "tx0", Entries: []*ledgerv1.Entry{
		{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 999},
	}})
	e.ledger.AddNetworkPayable(&ledgerv1.Transaction{Id: "tx1", Entries: []*ledgerv1.Entry{
		{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 530},
	}})
	e.ledger.AddNetworkPayable(&ledgerv1.Transaction{Id: "tx2", Entries: []*ledgerv1.Entry{
		{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 100},
	}})
	e.ledger.SetBalance("treasury_usdc", 5000)
	e.ledger.SetBalance("deposit_usdc", 0)
	e.sim.SetAdvice(date, match.Advice{NetMinor: 430, SettlementAddress: settleAddr})
	e.treasury.SetTransfer(&treasuryv1.Transfer{IntentKey: "settlement:" + date, Kind: "settlement", To: settleAddr, AmountBase: 4_300_000, Status: "confirmed"})
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 50_000_000, DepositAddressesBase: 4999, DustBase: 4999})
	e.svc = service.New(e.db.AppPool(2), service.Deps{
		Ledger: e.ledger, Pour: e.pour, Treasury: e.treasury, HTTP: &http.Client{Timeout: 5 * time.Second}, NetworkSimURL: e.sim.URL,
		BankSimURL: e.bank.URL,
	}, clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)))
	return e
}

func (e *env) run(key string) *reconv1.ReconRun {
	e.t.Helper()
	resp, err := e.svc.Run(context.Background(), &reconv1.RunRequest{BusinessDate: date, IdempotencyKey: key})
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.GetRun()
}

func (e *env) exceptions() []*reconv1.Exception {
	e.t.Helper()
	resp, err := e.svc.ListExceptions(context.Background(), &reconv1.ListExceptionsRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.GetExceptions()
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) offLedgerOutflow() {
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 91, TreasuryBase: 49_000_000, DepositAddressesBase: 4999, DustBase: 4999})
}

func (e *env) only(typ, ref string) *reconv1.Exception {
	e.t.Helper()
	ex := e.exceptions()
	if len(ex) != 1 || ex[0].GetType() != typ || ex[0].GetRef() != ref || ex[0].GetStatus() != "open" || ex[0].GetBusinessDate() != date {
		e.t.Fatalf("exceptions %v, want one open %s %q", ex, typ, ref)
	}
	return ex[0]
}

func TestRun_CleanDay_NoExceptions(t *testing.T) {
	e := newEnv(t)
	got := e.run("recon:" + date)
	if got.GetRunNo() != 1 || got.GetBlockNumber() != 90 || got.GetExceptionsOpened() != 0 || len(got.GetPending()) != 0 || got.GetBusinessDate() != date {
		t.Fatalf("run %v, want run 1 at block 90 with nothing opened", got)
	}
	if ex := e.exceptions(); len(ex) != 0 {
		t.Fatalf("exceptions %v, want none", ex)
	}
	if n := e.count(`select count(*) from outbox where event_type = 'recon.completed' and aggregate_type = 'recon' and aggregate_id = $1`, date); n != 1 {
		t.Fatalf("%d recon.completed events, want 1", n)
	}
}

func TestRun_OffLedgerOutflow_BalanceMismatch(t *testing.T) {
	e := newEnv(t)
	e.offLedgerOutflow()
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 1 {
		t.Fatalf("run %v, want one exception opened", got)
	}
	ex := e.only(match.AssetBreak, "")
	if want := "ledger 50004999 base, chain 49004999 base, in flight 0 base"; ex.GetDetail() != want {
		t.Fatalf("detail %q, want %q", ex.GetDetail(), want)
	}
	if n := e.count(`select count(*) from outbox where event_type = 'recon.exception.opened'`); n != 1 {
		t.Fatalf("%d recon.exception.opened events, want 1", n)
	}
}

// INV-9: 10.004999 USDC deposited credits 1000 cents and leaves 4999 base units of dust, and the comparison is exact
// in base units: one base unit either way is a break.
func TestRun_DustCounted_ExactMatch(t *testing.T) {
	e := newEnv(t)
	e.ledger.SetBalance("deposit_usdc", 1000)
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 50_000_000, DepositAddressesBase: 10_004_999, DustBase: 4999})
	if got := e.run("recon:1"); got.GetExceptionsOpened() != 0 {
		t.Fatalf("run %v: exceptions %v, want none", got, e.exceptions())
	}
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 91, TreasuryBase: 50_000_000, DepositAddressesBase: 10_004_998, DustBase: 4999})
	e.run("recon:2")
	e.only(match.AssetBreak, "")
}

func TestRun_DepositInFlight_PendingThenStale(t *testing.T) {
	e := newEnv(t)
	pending := &treasuryv1.Pending{Kind: "deposit", Ref: "0xd1:0", AmountBase: 2_000_000}
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 50_000_000, DepositAddressesBase: 2_004_999, DustBase: 4999,
		Pending: []*treasuryv1.Pending{pending}})
	first := e.run("recon:1")
	if first.GetExceptionsOpened() != 0 || len(first.GetPending()) != 1 || first.GetPending()[0].GetRef() != pending.GetRef() {
		t.Fatalf("first run %v, want the deposit pending and nothing opened", first)
	}
	if second := e.run("recon:2"); second.GetExceptionsOpened() != 1 || second.GetRunNo() != 2 {
		t.Fatalf("second run %v, want run 2 with one exception", second)
	}
	e.only(match.PendingStale, pending.GetRef())
}

func TestRun_SettlementAmountDiffers_Exception(t *testing.T) {
	e := newEnv(t)
	e.treasury.SetTransfer(&treasuryv1.Transfer{IntentKey: "settlement:" + date, Kind: "settlement", To: settleAddr, AmountBase: 4_310_000, Status: "confirmed"})
	e.run("recon:" + date)
	e.only(match.BatchTransferMismatch, "settlement:"+date)
}

func TestRecon_SettlementCheck_UsesBatchIntentKey(t *testing.T) {
	e := newEnv(t)
	retry := "settlement:" + date + ":2"
	e.pour.Set(&pourv1.Batch{BusinessDate: date, Status: "settled", FileId: "f", RecordCount: 2, NetMinor: 430, AdviceNetMinor: 430,
		TransferIntentKey: retry, TxHash: "0xdef"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 1, Kind: "purchase", AmountMinor: 540, InterchangeMinor: 10, Status: "posted", LedgerTransactionId: "tx1"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 2, Kind: "refund", AmountMinor: 100, Status: "posted", LedgerTransactionId: "tx2"},
	)
	e.treasury.SetTransfer(&treasuryv1.Transfer{IntentKey: "settlement:" + date, Kind: "settlement", To: settleAddr, AmountBase: 4_300_000, Status: "failed"})
	e.treasury.SetTransfer(&treasuryv1.Transfer{IntentKey: retry, Kind: "settlement", To: settleAddr, AmountBase: 4_300_000, Status: "confirmed"})
	e.run("recon:1")
	if ex := e.exceptions(); len(ex) != 0 {
		t.Fatalf("exceptions %v, want none: the retry confirmed the day's net", ex)
	}

	e.treasury.SetTransfer(&treasuryv1.Transfer{IntentKey: retry, Kind: "settlement", To: settleAddr, AmountBase: 4_310_000, Status: "confirmed"})
	e.run("recon:2")
	e.only(match.BatchTransferMismatch, retry)
}

func TestRun_RecordWithoutLedgerTx_Exception(t *testing.T) {
	e := newEnv(t)
	e.pour.Set(&pourv1.Batch{BusinessDate: date, Status: "settled", FileId: "f", RecordCount: 3, NetMinor: 430, TransferIntentKey: "settlement:" + date},
		&pourv1.ClearingRecord{FileId: "f", Seq: 1, Kind: "purchase", AmountMinor: 540, InterchangeMinor: 10, Status: "posted", LedgerTransactionId: "tx1"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 2, Kind: "refund", AmountMinor: 100, Status: "posted", LedgerTransactionId: "tx2"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 3, Kind: "purchase", AmountMinor: 200, Status: "posted", LedgerTransactionId: "tx-missing"},
	)
	e.run("recon:" + date)
	e.only(match.UnmatchedClearing, "f:3")
}

func TestRun_Rerun_SameResultNoDuplicates(t *testing.T) {
	e := newEnv(t)
	e.offLedgerOutflow()
	first, second := e.run("recon:1"), e.run("recon:2")
	if first.GetRunNo() != 1 || second.GetRunNo() != 2 || first.GetBlockNumber() != second.GetBlockNumber() {
		t.Fatalf("runs %v and %v, want runs 1 and 2 at one block", first, second)
	}
	if first.GetExceptionsOpened() != 1 || second.GetExceptionsOpened() != 0 {
		t.Fatalf("opened %d then %d, want 1 then 0", first.GetExceptionsOpened(), second.GetExceptionsOpened())
	}
	e.only(match.AssetBreak, "")
}

func TestRun_SameKeyOtherDate_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	e.run("recon:" + date)
	e.pour.Set(&pourv1.Batch{BusinessDate: "2026-12-06", Status: "running"})
	_, err := e.svc.Run(context.Background(), &reconv1.RunRequest{BusinessDate: "2026-12-06", IdempotencyKey: "recon:" + date})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err %v, want FailedPrecondition", err)
	}
}

func TestRun_DateNeverClosed_FailedPrecondition(t *testing.T) {
	e := newEnv(t)
	_, err := e.svc.Run(context.Background(), &reconv1.RunRequest{BusinessDate: "2026-12-01", IdempotencyKey: "recon:2026-12-01"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err %v, want FailedPrecondition", err)
	}
	if n := e.count(`select count(*) from recon_runs`); n != 0 {
		t.Fatalf("%d runs stored, want 0", n)
	}
}

func (e *env) runCall() func() (string, error) {
	return func() (string, error) {
		resp, err := e.svc.Run(context.Background(), &reconv1.RunRequest{BusinessDate: date, IdempotencyKey: "recon:" + date})
		return prototext.Format(resp), err
	}
}

func (e *env) assertOneRunOneException() {
	e.t.Helper()
	if n := e.count(`select count(*) from recon_runs`); n != 1 {
		e.t.Fatalf("%d runs, want 1", n)
	}
	e.only(match.AssetBreak, "")
	if n := e.count(`select count(*) from outbox`); n != 2 {
		e.t.Fatalf("%d outbox events, want 2 (one opened, one completed)", n)
	}
}

func TestRun_Duplicate(t *testing.T) {
	e := newEnv(t)
	e.offLedgerOutflow()
	idempotencytest.Duplicate(t, e.runCall())
	e.assertOneRunOneException()
	if n := e.treasury.Reads(); n != 1 {
		t.Fatalf("%d chain reads, want 1: a repeat returns the stored run", n)
	}
}

func TestRun_Concurrent(t *testing.T) {
	e := newEnv(t)
	e.offLedgerOutflow()
	idempotencytest.Concurrent(t, 8, e.runCall())
	e.assertOneRunOneException()
}

func (e *env) openOne() string {
	e.t.Helper()
	e.offLedgerOutflow()
	e.run("recon:" + date)
	return e.only(match.AssetBreak, "").GetId()
}

func (e *env) resolveCall(id, key string) func() (string, error) {
	return func() (string, error) {
		resp, err := e.svc.ResolveException(context.Background(), &reconv1.ResolveExceptionRequest{Id: id, Note: "treasury key rotated; refunded", IdempotencyKey: key})
		return prototext.Format(resp), err
	}
}

func (e *env) assertResolvedOnce(id string) {
	e.t.Helper()
	ex := e.exceptions()
	if len(ex) != 1 || ex[0].GetId() != id || ex[0].GetStatus() != "resolved" || ex[0].GetNote() != "treasury key rotated; refunded" || ex[0].GetResolvedAt() == nil {
		e.t.Fatalf("exceptions %v, want the one resolved with its note", ex)
	}
}

func TestResolveException_Duplicate(t *testing.T) {
	e := newEnv(t)
	id := e.openOne()
	idempotencytest.Duplicate(t, e.resolveCall(id, "resolve:1"))
	e.assertResolvedOnce(id)
}

func TestResolveException_Concurrent(t *testing.T) {
	e := newEnv(t)
	id := e.openOne()
	idempotencytest.Concurrent(t, 8, e.resolveCall(id, "resolve:1"))
	e.assertResolvedOnce(id)
}

func TestResolveException_NoteRequired(t *testing.T) {
	e := newEnv(t)
	id := e.openOne()
	_, err := e.svc.ResolveException(context.Background(), &reconv1.ResolveExceptionRequest{Id: id, Note: " ", IdempotencyKey: "resolve:1"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err %v, want InvalidArgument", err)
	}
	e.only(match.AssetBreak, "")
}

func TestResolveException_OtherKeyOrUnknown(t *testing.T) {
	e := newEnv(t)
	id := e.openOne()
	if _, err := e.resolveCall(id, "resolve:1")(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resolveCall(id, "resolve:2")(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("other key: err %v, want FailedPrecondition", err)
	}
	if _, err := e.resolveCall("0193a000-0000-7000-8000-000000000000", "resolve:3")(); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown id: err %v, want NotFound", err)
	}
	// The break is still there, but a resolved exception never reopens.
	if got := e.run("recon:again"); got.GetExceptionsOpened() != 0 {
		t.Fatalf("rerun opened %d, want 0", got.GetExceptionsOpened())
	}
	e.assertResolvedOnce(id)
}

func TestListExceptions_Filters(t *testing.T) {
	e := newEnv(t)
	id := e.openOne()
	for _, c := range []struct {
		req  *reconv1.ListExceptionsRequest
		want int
	}{
		{&reconv1.ListExceptionsRequest{BusinessDate: date, Status: "open"}, 1},
		{&reconv1.ListExceptionsRequest{BusinessDate: "2026-12-04"}, 0},
		{&reconv1.ListExceptionsRequest{Status: "resolved"}, 0},
	} {
		resp, err := e.svc.ListExceptions(context.Background(), c.req)
		if err != nil || len(resp.GetExceptions()) != c.want || (c.want == 1 && resp.GetExceptions()[0].GetId() != id) {
			t.Fatalf("%v: %v, %v; want %d", c.req, resp, err, c.want)
		}
	}
	if _, err := e.svc.ListExceptions(context.Background(), &reconv1.ListExceptionsRequest{Status: "closed"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad status: err %v, want InvalidArgument", err)
	}
}

func TestRecon_GetRun_ReturnsTheLatestRunForTheDate(t *testing.T) {
	e := newEnv(t)
	get := func(d string) (*reconv1.ReconRun, error) {
		resp, err := e.svc.GetRun(context.Background(), &reconv1.GetRunRequest{BusinessDate: d})
		return resp.GetRun(), err
	}
	if _, err := get(date); status.Code(err) != codes.NotFound {
		t.Fatalf("GetRun before any run: %v, want NotFound", err)
	}
	e.run("recon:1")
	e.offLedgerOutflow()
	second := e.run("recon:2")
	got, err := get(date)
	if err != nil || got.GetRunNo() != 2 || got.GetBlockNumber() != second.GetBlockNumber() || got.GetExceptionsOpened() != 1 {
		t.Fatalf("GetRun = %v, %v; want run 2 at block %d with 1 exception opened", got, err, second.GetBlockNumber())
	}
	if _, err := get("2026-12-04"); status.Code(err) != codes.NotFound {
		t.Fatalf("GetRun of another date: %v, want NotFound", err)
	}
	if _, err := get("2026-12-5"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("GetRun of a malformed date: %v, want InvalidArgument", err)
	}
	if n := e.count(`select count(*) from recon_runs`); n != 2 {
		t.Fatalf("%d runs stored, want 2: GetRun only reads", n)
	}
}

func TestListExceptions_FiltersByLifecycle(t *testing.T) {
	e := newEnv(t)
	e.pour.Set(&pourv1.Batch{BusinessDate: date, Status: "settled", FileId: "f", RecordCount: 3, NetMinor: 430, TransferIntentKey: "settlement:" + date},
		&pourv1.ClearingRecord{FileId: "f", Seq: 1, Kind: "purchase", AmountMinor: 540, InterchangeMinor: 10, Status: "posted", LedgerTransactionId: "tx1", LifecycleId: "lc-fine"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 2, Kind: "refund", AmountMinor: 100, Status: "posted", LedgerTransactionId: "tx2", LifecycleId: "lc-refund"},
		&pourv1.ClearingRecord{FileId: "f", Seq: 3, Kind: "purchase", AmountMinor: 200, Status: "posted", LedgerTransactionId: "tx-missing", LifecycleId: "lc-missing"},
	)
	e.run("recon:" + date)
	list := func(lifecycle, st string) []*reconv1.Exception {
		t.Helper()
		resp, err := e.svc.ListExceptions(context.Background(), &reconv1.ListExceptionsRequest{LifecycleId: lifecycle, Status: st})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetExceptions()
	}
	if got := list("lc-missing", "open"); len(got) != 1 || got[0].GetType() != match.UnmatchedClearing || got[0].GetRef() != "f:3" {
		t.Fatalf("exceptions for lc-missing %v, want the one unmatched_clearing at f:3", got)
	}
	for _, lc := range []string{"lc-fine", "lc-refund", "lc-unknown"} {
		if got := list(lc, ""); len(got) != 0 {
			t.Errorf("exceptions for %s %v, want none", lc, got)
		}
	}
	if got := list("lc-missing", "resolved"); len(got) != 0 {
		t.Errorf("resolved exceptions for lc-missing %v, want none while it is open", got)
	}
	if got := list("", ""); len(got) != 1 {
		t.Errorf("exceptions without a lifecycle %v, want all (1)", got)
	}
}
