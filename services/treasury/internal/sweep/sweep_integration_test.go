//go:build integration

package sweep_test

import (
	"context"
	"math"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }

const amount = 10_004_999 // 10.004999 USDC: 1000 cents and 4999 base units of dust

type fixture struct {
	*treasurytest.Env
	acts    *sweep.Activities
	deposit common.Address
	ref     string
	key     string
}

// credited makes a 10.004999 USDC deposit to acct-1's address and runs the scanner until it is credited.
func credited(t *testing.T) *fixture {
	t.Helper()
	e := treasurytest.Start(t)
	scan := e.Scanner(&treasurytest.FakeStarter{})
	tick := func() {
		if err := scan.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	tick() // seed the cursor before the deposit
	f := &fixture{Env: e, acts: e.Sweeps(), deposit: e.DepositAddress(t, "acct-1")}
	e.Ledger.AddAccount("customer:acct-1")
	tx := e.Deposit(t, f.deposit, amount)
	e.Anvil.Mine(9)
	tick()
	d := e.DepositOf(t, tx)
	if d.Status != "credited" {
		t.Fatalf("deposit is %s, want credited", d.Status)
	}
	f.ref = sweep.Ref(d.TxHash, d.LogIndex)
	f.key = sweep.IntentKey(f.ref)
	return f
}

func (f *fixture) prepare(t *testing.T) sweep.PrepareResult {
	t.Helper()
	p, err := f.acts.PrepareSweep(context.Background(), f.ref)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	return p
}

func (f *fixture) finish(t *testing.T) {
	t.Helper()
	if err := f.acts.FinishSweep(context.Background(), f.ref); err != nil {
		t.Fatalf("finish: %v", err)
	}
}

// sweepAll runs the sweep the way the workflow does: prepare, transfer to ten confirmations, finish.
func (f *fixture) sweepAll(t *testing.T) {
	t.Helper()
	if !f.prepare(t).Transfer {
		t.Fatal("prepare found nothing to transfer")
	}
	f.SignAndSubmit(t, f.key, 1)
	f.Anvil.Mine(10)
	f.AwaitConfirm(t, f.key)
	f.finish(t)
}

func (f *fixture) sweepPosts() int {
	n := 0
	for _, p := range f.Ledger.Posts() {
		if p.GetIdempotencyKey() == f.key {
			n++
		}
	}
	return n
}

func (f *fixture) sweepEvents(t *testing.T) []*eventsv1.SweepConfirmed {
	t.Helper()
	var out []*eventsv1.SweepConfirmed
	for _, ev := range f.Events(t) {
		if ev.Type == "sweep.confirmed" {
			if ev.AggregateType != "deposit" || ev.AggregateID != f.ref {
				t.Fatalf("sweep.confirmed on %s %s, want deposit %s", ev.AggregateType, ev.AggregateID, f.ref)
			}
			out = append(out, ev.Payload.(*eventsv1.SweepConfirmed))
		}
	}
	return out
}

func (f *fixture) sweepTransfers(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.DB.Owner.QueryRow(context.Background(), `select count(*) from transfers where kind = 'sweep'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// submitFromOther sends the stored sweep call data from an impersonated, funded account and mines it.
func (f *fixture) submitFromOther(t *testing.T) *types.Receipt {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other := crypto.PubkeyToAddress(k.PublicKey)
	f.Anvil.Impersonate(other)
	f.Anvil.SetBalance(other, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	hash := f.Anvil.Send(ethereum.CallMsg{From: other, To: &f.Anvil.Token, Data: f.Transfer(t, f.key).CallData, Gas: 100_000})
	f.Anvil.Mine(1)
	return f.Anvil.WaitMined(hash)
}

func TestSweep_FullAmountMoved_PostedAfterDeposit(t *testing.T) {
	f := credited(t)
	treasuryBefore := f.Anvil.BalanceOf(f.Treasury)
	f.sweepAll(t)

	if got := f.Ledger.Net("customer:acct-1"); got != -1000 {
		t.Fatalf("customer net %d, want -1000 (credited 1000 cents)", got)
	}
	if dep, tre := f.Ledger.Net("deposit_usdc"), f.Ledger.Net("treasury_usdc"); dep != 0 || tre != 1000 {
		t.Fatalf("deposit_usdc %d and treasury_usdc %d, want 0 and +1000", dep, tre)
	}
	d := f.Deposits(t)[0]
	if d.Status != "swept" || d.DustBase != 4999 {
		t.Fatalf("row %s with dust %d, want swept with 4999", d.Status, d.DustBase)
	}
	if got := f.Anvil.BalanceOf(f.deposit); got != 0 {
		t.Fatalf("deposit address holds %d, want 0: the dust is swept too", got)
	}
	if got := f.Anvil.BalanceOf(f.Treasury) - treasuryBefore; got != amount {
		t.Fatalf("treasury is up %d base units, want exactly %d", got, amount)
	}
	posts := f.Ledger.Posts()
	if len(posts) != 2 || posts[0].GetIdempotencyKey() != "dep:"+f.ref || posts[1].GetIdempotencyKey() != f.key || posts[1].GetType() != "sweep" {
		t.Fatalf("postings %v, want dep:%s then %s", posts, f.ref, f.key)
	}
	f.finish(t) // a retry after the commit
	events := f.sweepEvents(t)
	o := f.Transfer(t, f.key)
	if len(events) != 1 || events[0].GetTxHash() != o.TxHash || events[0].GetAmountBase() != amount || events[0].GetAccountId() != "acct-1" ||
		events[0].GetBlockNumber() != uint64(*o.BlockNumber) { //nolint:gosec // G115: a test chain's height
		t.Fatalf("sweep.confirmed %v, want one with the sweep's hash %s and the full amount", events, o.TxHash)
	}
	if f.sweepPosts() != 1 {
		t.Fatalf("%d sweep postings, want 1", f.sweepPosts())
	}
}

func TestSweep_ReplayRefusedByToken_OnePosting(t *testing.T) {
	f := credited(t)
	f.sweepAll(t)
	signings := f.Signer.Signings()
	if r := f.submitFromOther(t); r.Status != types.ReceiptStatusFailed {
		t.Fatal("the token accepted the same authorization twice")
	}
	if p := f.prepare(t); p.Transfer {
		t.Fatal("prepare after the sweep wants another transfer")
	}
	f.finish(t)
	if f.Signer.Signings() != signings || f.sweepTransfers(t) != 1 || f.sweepPosts() != 1 {
		t.Fatalf("signings %d->%d, %d sweep transfers, %d sweep postings; want no new signing, 1, 1",
			signings, f.Signer.Signings(), f.sweepTransfers(t), f.sweepPosts())
	}
}

func TestSweep_DepositAddressNeverHoldsEth(t *testing.T) {
	f := credited(t)
	balance := func() *big.Int {
		b, err := f.Anvil.Client.BalanceAt(context.Background(), f.deposit, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if b := balance(); b.Sign() != 0 {
		t.Fatalf("deposit address holds %s wei before the sweep", b)
	}
	f.sweepAll(t)
	if b := balance(); b.Sign() != 0 {
		t.Fatalf("deposit address holds %s wei after the sweep, want 0: treasury pays the gas", b)
	}
}

func TestSweep_AuthorizationSubmittedByOther_PostedOnce(t *testing.T) {
	f := credited(t)
	if !f.prepare(t).Transfer {
		t.Fatal("prepare found nothing to transfer")
	}
	if r := f.submitFromOther(t); r.Status != types.ReceiptStatusSuccessful {
		t.Fatal("the other account's submission of our authorization reverted")
	}
	f.SignAndSubmit(t, f.key, 1)
	f.Anvil.Mine(10)
	o, err := f.Acts.Await(context.Background(), f.key)
	if err != nil || o.Verdict != transfer.Reverted {
		t.Fatalf("await: %+v, %v; want reverted (the nonce was used first)", o, err)
	}
	if err := f.Acts.Fail(context.Background(), f.key); err != nil {
		t.Fatal(err)
	}
	f.finish(t)
	f.finish(t)
	if f.sweepPosts() != 1 || f.Ledger.Net("treasury_usdc") != 1000 {
		t.Fatalf("%d sweep postings, treasury_usdc %d; want 1 and +1000", f.sweepPosts(), f.Ledger.Net("treasury_usdc"))
	}
	events := f.sweepEvents(t)
	if len(events) != 1 || events[0].GetTxHash() != "" || events[0].GetBlockNumber() != 0 {
		t.Fatalf("sweep.confirmed %v, want one with no hash of ours", events)
	}
	if got := f.Anvil.BalanceOf(f.deposit); got != 0 {
		t.Fatalf("deposit address holds %d, want 0", got)
	}
}

func TestSweep_PrepareRetried_NoSecondSignatureNoSecondNonce(t *testing.T) {
	f := credited(t)
	// A crash after the signer answered and before Plan: the retry must ask exactly the same thing.
	nonce := crypto.Keccak256Hash([]byte(f.key))
	if _, err := f.Signer.SignTransferAuthorization(context.Background(), &signerv1.SignTransferAuthorizationRequest{
		IdempotencyKey: "auth:" + f.key, KeyLabel: "dep:acct-1", From: f.deposit.Hex(), To: f.Treasury.Hex(), ValueBase: amount,
		ValidAfter: 0, ValidBefore: math.MaxInt64, Nonce: nonce.Bytes(),
	}); err != nil {
		t.Fatal(err)
	}
	signings := f.Signer.Signings()
	f.prepare(t)
	f.prepare(t)
	var next int64
	if err := f.DB.Owner.QueryRow(context.Background(), `select next_nonce from nonces where address = $1`, f.Treasury.Hex()).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if f.Signer.Signings() != signings || f.sweepTransfers(t) != 1 || next != 1 {
		t.Fatalf("signings %d->%d, %d sweep transfers, next nonce %d; want no new signing, 1, 1", signings, f.Signer.Signings(), f.sweepTransfers(t), next)
	}
	auth, _, err := usdc.UnpackTransferWithAuthorization(f.Transfer(t, f.key).CallData)
	if err != nil || auth.From != f.deposit || auth.To != f.Treasury || auth.Value != amount || auth.Nonce != nonce {
		t.Fatalf("stored authorization %+v (%v), want the deposit's full amount to treasury under keccak256(key)", auth, err)
	}
}
