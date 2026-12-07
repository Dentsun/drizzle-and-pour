//go:build integration

package dayclose_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/dayclose"
	"github.com/Dentsun/drizzle-and-pour/services/pour/internal/pourtest"
)

const (
	settlementAddress = "0x00000000000000000000000000000000000000a4"
	dayNet            = int64(1613) // the net of records(t)
)

// call runs one activity by name and decodes its result into out, when out is not nil.
func (e *env) call(name string, in, out any) error {
	v, err := e.acts.ExecuteActivity(name, in)
	if err != nil || out == nil {
		return err
	}
	return v.Get(out)
}

func (e *env) mustCall(t *testing.T, name string, in, out any) {
	t.Helper()
	if err := e.call(name, in, out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// computed posts records(t) for day and computes its net.
func (e *env) computed(t *testing.T) dayclose.FileRef {
	t.Helper()
	ref := e.settled(t, day, records(t))
	if err := e.computeNet(ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

// settling takes the computed day through the advice, liquidity and payment steps.
func (e *env) settling(t *testing.T) dayclose.FileRef {
	t.Helper()
	ref := e.computed(t)
	e.sim.ServeAdvice(day, dayNet, settlementAddress)
	e.treasury.SetBalance(1_000_000)
	e.mustCall(t, "CheckAdvice", day, nil)
	e.mustCall(t, "EnsureLiquidity", liquidity(), nil)
	e.mustCall(t, "SendSettlement", send(), nil)
	return ref
}

func liquidity() dayclose.LiquidityInput {
	return dayclose.LiquidityInput{Key: "liq:" + day, BusinessDate: day, NetMinor: dayNet}
}

func send() dayclose.SendInput {
	return dayclose.SendInput{Key: "settlement:" + day, BusinessDate: day, To: settlementAddress, NetMinor: dayNet}
}

type batchRow struct {
	status, reason, intent, txHash string
	advice, net                    int64
}

func (e *env) row(t *testing.T) batchRow {
	t.Helper()
	var b batchRow
	err := e.db.Owner.QueryRow(context.Background(), `select status, coalesce(block_reason, ''), coalesce(transfer_intent_key, ''),
		coalesce(tx_hash, ''), advice_net_minor, net_minor from settlement_batches where business_date = $1`, day).
		Scan(&b.status, &b.reason, &b.intent, &b.txHash, &b.advice, &b.net)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (e *env) events(t *testing.T, eventType string) int {
	t.Helper()
	return e.count(t, `select count(*) from outbox where event_type = $1`, eventType)
}

func (e *env) statusCall(call func() error) func() (string, error) {
	return func() (string, error) {
		if err := call(); err != nil {
			return "", err
		}
		var status string
		err := e.db.Owner.QueryRow(context.Background(), `select status from settlement_batches where business_date = $1`, day).Scan(&status)
		return status, err
	}
}

func postInput() dayclose.PostInput {
	return dayclose.PostInput{Key: "stl:" + day, BusinessDate: day, NetMinor: dayNet, IntentKey: "settlement:" + day, TxHash: "0xabc"}
}

func (e *env) requireOneSettlement(t *testing.T) {
	t.Helper()
	if n := e.ledger.Effects("stl:" + day); n != 1 {
		t.Fatalf("%d stl postings, want 1", n)
	}
	if n := e.events(t, "settlement.confirmed"); n != 1 {
		t.Fatalf("%d settlement.confirmed events, want 1", n)
	}
	if b := e.row(t); b.status != "settled" || b.txHash != "0xabc" {
		t.Fatalf("batch %+v, want settled with tx hash 0xabc", b)
	}
}

func TestPostSettlement_Duplicate_OnePosting(t *testing.T) {
	e := newEnv(t)
	e.settling(t)
	idempotencytest.Duplicate(t, e.statusCall(func() error { return e.call("PostSettlement", postInput(), nil) }))
	e.requireOneSettlement(t)

	posts := e.ledger.Posts()
	p := posts[slices.IndexFunc(posts, func(p *ledgerv1.PostTransactionRequest) bool { return p.GetIdempotencyKey() == "stl:"+day })]
	entries := p.GetEntries()
	if p.GetType() != "settlement" || p.GetBusinessDate() != day || len(entries) != 2 ||
		entries[0].GetAccountCode() != "network_payable" || entries[0].GetDirection() != ledgerv1.Direction_DIRECTION_DEBIT || entries[0].GetAmountMinor() != dayNet ||
		entries[1].GetAccountCode() != "treasury_usdc" || entries[1].GetDirection() != ledgerv1.Direction_DIRECTION_CREDIT || entries[1].GetAmountMinor() != dayNet {
		t.Fatalf("posting %v, want settlement on %s: debit network_payable, credit treasury_usdc, %d each", p, day, dayNet)
	}
	if ref := p.GetReference().AsMap(); ref["tx_hash"] != "0xabc" || ref["transfer_intent_key"] != "settlement:"+day {
		t.Fatalf("reference %v, want the transfer's intent key and hash", ref)
	}
	ev := outboxPayloads[eventsv1.SettlementConfirmed](t, e, "settlement.confirmed")[0]
	if ev.GetBusinessDate() != day || ev.GetNetMinor() != dayNet || ev.GetTransferIntentKey() != "settlement:"+day || ev.GetTxHash() != "0xabc" {
		t.Fatalf("settlement.confirmed %v", ev)
	}
}

func TestPostSettlement_Concurrent_OnePosting(t *testing.T) {
	e := newEnv(t)
	e.settling(t)
	idempotencytest.Concurrent(t, 4, e.statusCall(func() error {
		_, err := newActs(e.a).ExecuteActivity("PostSettlement", postInput())
		return err
	}))
	e.requireOneSettlement(t)
}

func TestCheckAdvice_Mismatch_OneBlockedOneException_EvenWhenRepeated(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.sim.ServeAdvice(day, dayNet-13, settlementAddress)
	for range 2 {
		var advice dayclose.Advice
		e.mustCall(t, "CheckAdvice", day, &advice)
		if advice.Matches || advice.NetMinor != dayNet-13 {
			t.Fatalf("advice %+v, want a mismatch of %d", advice, dayNet-13)
		}
	}
	if b := e.row(t); b.status != "blocked" || b.reason != "advice_mismatch" || b.advice != dayNet-13 {
		t.Fatalf("batch %+v, want blocked by advice_mismatch with the advised net", b)
	}
	blocked := outboxPayloads[eventsv1.SettlementBlocked](t, e, "settlement.blocked")
	if len(blocked) != 1 || blocked[0].GetReason() != "advice_mismatch" || blocked[0].GetBusinessDate() != day {
		t.Fatalf("settlement.blocked %v, want one advice_mismatch", blocked)
	}
	ex := outboxPayloads[eventsv1.SettlementException](t, e, "settlement.exception")
	if len(ex) != 1 || ex[0].GetType() != "advice_mismatch" || ex[0].GetExpectedMinor() != dayNet || ex[0].GetActualMinor() != dayNet-13 {
		t.Fatalf("settlement.exception %v, want one advice_mismatch, expected %d, actual %d", ex, dayNet, dayNet-13)
	}

	e.sim.ServeAdvice(day, dayNet, settlementAddress)
	var advice dayclose.Advice
	e.mustCall(t, "CheckAdvice", day, &advice)
	if !advice.Matches || advice.SettlementAddress != settlementAddress {
		t.Fatalf("advice %+v after the fix, want a match to %s", advice, settlementAddress)
	}
	if b := e.row(t); b.status != "computed" || b.reason != "" {
		t.Fatalf("batch %+v after the fix, want computed and no reason", b)
	}
}

func TestCheckAdvice_NotCutYet_Retryable(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	if err := e.call("CheckAdvice", day, nil); err == nil {
		t.Fatal("CheckAdvice succeeded with no advice served, want a retryable error")
	}
	if b := e.row(t); b.status != "computed" {
		t.Fatalf("batch %+v, want it left computed", b)
	}
}

func TestEnsureLiquidity_Short_OneExceptionAcrossRetries(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.treasury.SetBalance(1000)
	e.treasury.SetBuffer(100)
	for range 3 {
		err := e.call("EnsureLiquidity", liquidity(), nil)
		var appErr *temporal.ApplicationError
		if err == nil || (errors.As(err, &appErr) && appErr.NonRetryable()) {
			t.Fatalf("EnsureLiquidity while short: %v, want a retryable error", err)
		}
	}
	if b := e.row(t); b.status != "blocked" || b.reason != "liquidity_shortfall" {
		t.Fatalf("batch %+v, want blocked by liquidity_shortfall", b)
	}
	if n := e.events(t, "settlement.blocked"); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
	ex := outboxPayloads[eventsv1.SettlementException](t, e, "settlement.exception")
	if len(ex) != 1 || ex[0].GetType() != "liquidity_shortfall" || ex[0].GetExpectedMinor() != dayNet+100 || ex[0].GetActualMinor() != 1000 {
		t.Fatalf("settlement.exception %v, want one liquidity_shortfall, expected %d, actual 1000", ex, dayNet+100)
	}

	e.treasury.SetBalance(1_000_000)
	e.mustCall(t, "EnsureLiquidity", liquidity(), nil)
	if b := e.row(t); b.status != "blocked" {
		t.Fatalf("batch %+v once funded, want still blocked until the transfer is requested", b)
	}
	e.sim.ServeAdvice(day, dayNet, settlementAddress)
	e.mustCall(t, "SendSettlement", send(), nil)
	if b := e.row(t); b.status != "settling" || b.reason != "" {
		t.Fatalf("batch %+v after the transfer request, want settling with no reason", b)
	}
}

func TestSendSettlement_Duplicate_OneIntent(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	idempotencytest.Duplicate(t, e.statusCall(func() error { return e.call("SendSettlement", send(), nil) }))
	if n := e.treasury.Effects("settlement:" + day); n != 1 {
		t.Fatalf("%d transfers stored, want 1 (INV-7)", n)
	}
	if b := e.row(t); b.status != "settling" || b.intent != "settlement:"+day || b.txHash == "" {
		t.Fatalf("batch %+v, want settling with the intent key and the transfer's hash", b)
	}
	for _, c := range e.treasury.Calls() {
		if c.GetIntentKey() != "settlement:"+day || c.GetToAddress() != settlementAddress || c.GetAmountMinor() != dayNet {
			t.Fatalf("SendSettlement request %v, want settlement:%s of %d to the advice's address", c, day, dayNet)
		}
	}
}

func TestSendSettlement_SameKeyOtherAmount_NotRetried(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.mustCall(t, "SendSettlement", send(), nil)
	other := send()
	other.NetMinor++
	err := e.call("SendSettlement", other, nil)
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || !appErr.NonRetryable() {
		t.Fatalf("SendSettlement with another amount: %v, want a non-retryable error", err)
	}
	if n := e.treasury.Effects("settlement:" + day); n != 1 {
		t.Fatalf("%d transfers stored, want 1 (INV-7)", n)
	}
}

func TestWaitTransfer_RetriesUntilItEnds_FailedBlocksOnce(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.mustCall(t, "SendSettlement", send(), nil)
	in := dayclose.TransferInput{Key: "settlement:" + day, BusinessDate: day}
	if err := e.call("WaitTransfer", in, nil); err == nil {
		t.Fatal("WaitTransfer on a submitted transfer succeeded, want a retryable error")
	}
	if b := e.row(t); b.txHash == "" {
		t.Fatalf("batch %+v, want the submitted transfer's hash", b)
	}
	e.treasury.Fail("settlement:" + day)
	var res dayclose.TransferResult
	e.mustCall(t, "WaitTransfer", in, &res)
	if !res.Failed {
		t.Fatalf("result %+v, want failed", res)
	}
	e.mustCall(t, "BlockTransferFailed", day, nil)
	e.mustCall(t, "BlockTransferFailed", day, nil)
	if b := e.row(t); b.status != "blocked" || b.reason != "transfer_failed" || b.intent != "settlement:"+day {
		t.Fatalf("batch %+v, want blocked by transfer_failed, the intent kept", b)
	}
	if n := e.events(t, "settlement.blocked"); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
	e.treasury.Confirm("settlement:" + day)
	e.mustCall(t, "WaitTransfer", in, &res)
	if res.Failed || res.TxHash == "" {
		t.Fatalf("result %+v, want confirmed with a hash", res)
	}
	if n := e.treasury.Effects("settlement:" + day); n != 1 {
		t.Fatalf("%d transfers stored, want 1 (INV-7)", n)
	}
}

func TestWaitTransfer_Unverified_BlocksOnceAsTransferUnverified(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.mustCall(t, "SendSettlement", send(), nil)
	e.treasury.Unverify("settlement:" + day)
	var res dayclose.TransferResult
	e.mustCall(t, "WaitTransfer", dayclose.TransferInput{Key: "settlement:" + day, BusinessDate: day}, &res)
	if res != (dayclose.TransferResult{Unverified: true}) {
		t.Fatalf("result %+v, want unverified", res)
	}
	e.mustCall(t, "BlockTransferUnverified", day, nil)
	e.mustCall(t, "BlockTransferUnverified", day, nil)
	if b := e.row(t); b.status != "blocked" || b.reason != "transfer_unverified" || b.intent != "settlement:"+day {
		t.Fatalf("batch %+v, want blocked by transfer_unverified, the intent kept", b)
	}
	if n := e.events(t, "settlement.blocked"); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
}

func TestWaitTransfer_Cancelled_BlocksOnceAsTransferCancelled(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.mustCall(t, "SendSettlement", send(), nil)
	e.treasury.Cancel("settlement:" + day)
	var res dayclose.TransferResult
	e.mustCall(t, "WaitTransfer", dayclose.TransferInput{Key: "settlement:" + day, BusinessDate: day}, &res)
	if res != (dayclose.TransferResult{Cancelled: true}) {
		t.Fatalf("result %+v, want cancelled", res)
	}
	e.mustCall(t, "BlockTransferCancelled", day, nil)
	e.mustCall(t, "BlockTransferCancelled", day, nil)
	if b := e.row(t); b.status != "blocked" || b.reason != "transfer_cancelled" || b.intent != "settlement:"+day {
		t.Fatalf("batch %+v, want blocked by transfer_cancelled, the intent kept", b)
	}
	if n := e.events(t, "settlement.blocked"); n != 1 {
		t.Fatalf("%d settlement.blocked events, want 1", n)
	}
}

func TestWaitTransfer_Cancelling_Retries(t *testing.T) {
	e := newEnv(t)
	e.computed(t)
	e.mustCall(t, "SendSettlement", send(), nil)
	key := "settlement:" + day
	e.treasury.Unverify(key)
	if _, err := e.treasury.CancelUnverified(context.Background(), &treasuryv1.CancelUnverifiedRequest{IntentKey: key}); err != nil {
		t.Fatal(err)
	}
	before := e.row(t)
	if err := e.call("WaitTransfer", dayclose.TransferInput{Key: key, BusinessDate: day}, nil); err == nil {
		t.Fatal("WaitTransfer on a cancelling transfer succeeded, want a retryable error until it ends")
	}
	if b := e.row(t); b != before {
		t.Fatalf("batch %+v after the wait, want it untouched: %+v", b, before)
	}
}

func TestComputeNet_DoesNotOverwriteSettlingBatch(t *testing.T) {
	e := newEnv(t)
	ref := e.settling(t)
	var net dayclose.Net
	e.mustCall(t, "ComputeNet", ref, &net)
	if net != (dayclose.Net{NetMinor: dayNet}) {
		t.Fatalf("ComputeNet = %+v, want the stored net %d", net, dayNet)
	}
	if b := e.row(t); b.status != "settling" || b.intent != "settlement:"+day {
		t.Fatalf("batch %+v, want it left settling", b)
	}
}

func TestComputeNet_DoesNotClearAnAdviceBlock(t *testing.T) {
	e := newEnv(t)
	ref := e.computed(t)
	e.sim.ServeAdvice(day, dayNet+1, settlementAddress)
	e.mustCall(t, "CheckAdvice", day, nil)
	e.mustCall(t, "ComputeNet", ref, nil)
	if b := e.row(t); b.status != "blocked" || b.reason != "advice_mismatch" {
		t.Fatalf("batch %+v, want the advice block kept", b)
	}
}

func TestReopenUnknownCards_PostsAgainWhenTheCardIsKnown(t *testing.T) {
	e := newEnv(t)
	recs := records(t)
	e.cards(t, recs[:1])
	ref := e.accept(t, day, recs)
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	var net dayclose.Net
	e.mustCall(t, "ComputeNet", ref, &net)
	if !net.Blocked {
		t.Fatalf("ComputeNet = %+v, want blocked", net)
	}
	blocked := outboxPayloads[eventsv1.SettlementBlocked](t, e, "settlement.blocked")
	if len(blocked) != 1 || blocked[0].GetReason() != "unknown_card" {
		t.Fatalf("settlement.blocked %v, want one unknown_card", blocked)
	}

	e.cards(t, recs[1:])
	e.mustCall(t, "ReopenUnknownCards", ref, nil)
	if b := e.row(t); b.status != "blocked" || b.reason != "unknown_card" {
		t.Fatalf("batch %+v after reopening, want still blocked until the net", b)
	}
	if err := e.post(ref); err != nil {
		t.Fatal(err)
	}
	e.mustCall(t, "ComputeNet", ref, &net)
	if net != (dayclose.Net{NetMinor: dayNet}) {
		t.Fatalf("ComputeNet = %+v, want net %d", net, dayNet)
	}
	for _, r := range e.stored(t, ref) {
		if strings.Fields(r)[1] != "posted" {
			t.Fatalf("records %q, want every one posted", e.stored(t, ref))
		}
	}
	if b := e.row(t); b.status != "computed" || b.reason != "" {
		t.Fatalf("batch %+v, want computed", b)
	}
	if n := e.events(t, "settlement.blocked"); n != 1 {
		t.Fatalf("%d settlement.blocked events, want still 1", n)
	}
}

func TestConfirmSettled_PastTimeout_OneUnconfirmedException(t *testing.T) {
	e := newEnv(t)
	var ok bool
	if err := e.call("ConfirmSettled", dayclose.ConfirmInput{BusinessDate: day, Since: e.clock.Now()}, &ok); err == nil {
		t.Fatal("ConfirmSettled before the timeout succeeded unconfirmed, want a retryable error")
	}
	e.mustCall(t, "ConfirmSettled", dayclose.ConfirmInput{BusinessDate: day, Since: e.clock.Now().Add(-11 * time.Minute)}, &ok)
	if ok {
		t.Fatal("ConfirmSettled = true with nothing settled")
	}
	ex := outboxPayloads[eventsv1.SettlementException](t, e, "settlement.exception")
	if len(ex) != 1 || ex[0].GetType() != "network_unconfirmed" || ex[0].GetExpectedMinor() != 0 || ex[0].GetActualMinor() != 0 {
		t.Fatalf("settlement.exception %v, want one network_unconfirmed with no amounts", ex)
	}

	e.sim.Settle(day, "0xabc")
	e.mustCall(t, "ConfirmSettled", dayclose.ConfirmInput{BusinessDate: day, Since: e.clock.Now()}, &ok)
	if !ok {
		t.Fatal("ConfirmSettled = false once network-sim confirmed")
	}
}

func TestFinishWithoutTransfer_And_MarkReceivable_OnlyFromComputed(t *testing.T) {
	for _, tc := range []struct{ activity, want string }{{"FinishWithoutTransfer", "settled"}, {"MarkReceivable", "receivable"}} {
		t.Run(tc.activity, func(t *testing.T) {
			e := newEnv(t)
			e.computed(t)
			e.mustCall(t, tc.activity, day, nil)
			e.mustCall(t, tc.activity, day, nil)
			if b := e.row(t); b.status != tc.want {
				t.Fatalf("batch %+v, want %s", b, tc.want)
			}
			if n := e.count(t, `select count(*) from outbox where aggregate_type = 'settlement'`); n != 0 {
				t.Fatalf("%d settlement events, want none", n)
			}
		})
	}
}

func TestMigration_SettlementColumnsWritableByPourApp(t *testing.T) {
	e := newEnv(t)
	app := e.db.AppPool(1)
	ctx := context.Background()
	if _, err := app.Exec(ctx, `insert into settlement_batches (business_date, status, run_id, created_at, updated_at)
		values ($1, 'running', 'r', now(), now())`, day); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"blocked", "computed", "settling", "settled", "receivable"} {
		if _, err := app.Exec(ctx, `update settlement_batches set status = $2, advice_net_minor = 1, block_reason = 'transfer_failed',
			transfer_intent_key = 'settlement:x', tx_hash = '0x1', updated_at = now() where business_date = $1`, day, status); err != nil {
			t.Fatalf("pour_app setting %s: %v", status, err)
		}
	}
	for _, bad := range []string{`status = 'paid'`, `block_reason = 'other'`} {
		if _, err := app.Exec(ctx, fmt.Sprintf(`update settlement_batches set %s where business_date = $1`, bad), day); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
}

// The real activities' close for a negative day ends receivable with recon run and nothing paid.
func TestDailyClose_NegativeNet_ReceivableAndRecon(t *testing.T) {
	e := newEnv(t)
	refund := pourtest.Record{Seq: 1, LifecycleID: "L-refund", Kind: "refund", PAN: cardNumber(t), AmountMinor: 300, Currency: "USD",
		Final: true, MCC: "5814", Merchant: "Coffee"}
	e.cards(t, []pourtest.Record{refund})
	e.sim.Serve(day, pourtest.File(t, day, []pourtest.Record{refund}, nil))
	if err := e.closeDay(t, day, -300); err != nil {
		t.Fatal(err)
	}
	if b := e.row(t); b.status != "receivable" || b.net != -300 {
		t.Fatalf("batch %+v, want receivable at -300", b)
	}
	if len(e.treasury.Calls()) != 0 || e.ledger.Effects("stl:"+day) != 0 {
		t.Fatal("a negative day paid or posted a settlement")
	}
	if got := e.recon.Runs(); !slices.Equal(got, []string{"recon:" + day}) {
		t.Fatalf("recon runs %v, want recon:%s", got, day)
	}
}
