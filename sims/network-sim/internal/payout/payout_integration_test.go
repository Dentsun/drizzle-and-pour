//go:build integration

package payout_test

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/payout"
)

func TestMain(m *testing.M) { os.Exit(networksimtest.Main(m)) }

// walletKey is the published development key of Anvil's account 4, the settlement wallet; it holds Anvil's dev ether.
const walletKey = "47e179ec197488593b187f80a00eb0da91f1b9d0b13f8733639f19c30a34926a" //nolint:gosec // a published Anvil dev key; gitleaks:allow

const (
	day    = "2026-12-05"
	shop   = "SHOP30000000001"
	grocer = "SIMGROCER000001"
)

var (
	shopWallet   = common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	grocerWallet = common.HexToAddress("0x976EA74026E726554dB657fA54763abd0C3a0aa9")
	bothPaid     = map[string]common.Address{shop: shopWallet, grocer: grocerWallet}
)

type rig struct {
	db     *networksimtest.DB
	anvil  *anviltest.Anvil
	key    *ecdsa.PrivateKey
	wallet common.Address
}

// newRig starts a private Anvil with the token deployed and the settlement wallet holding funds (in cents) of USDC.
func newRig(t *testing.T, funds int64) *rig {
	t.Helper()
	t.Parallel()
	r := &rig{db: networksimtest.New(t), anvil: anviltest.Start(t)}
	r.anvil.DeployToken()
	key, err := crypto.HexToECDSA(walletKey)
	if err != nil {
		t.Fatal(err)
	}
	r.key, r.wallet = key, crypto.PubkeyToAddress(key.PublicKey)
	if funds > 0 {
		r.anvil.Mint(r.wallet, usdc.BaseFromCents(funds))
	}
	return r
}

func (r *rig) payer(addresses map[string]common.Address) *payout.Payer {
	return payout.New(r.db.AppPool(4), r.anvil.Client, clock.NewFake(time.Date(2026, 12, 6, 0, 5, 0, 0, time.UTC)), payout.Options{
		Token: r.anvil.Token, ChainID: anviltest.ChainID, Key: r.key, Addresses: addresses,
	})
}

func tick(t *testing.T, p *payout.Payer) {
	t.Helper()
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type row struct {
	status, txHash string
	nonce          *int64
	payout         int64
}

func (r *rig) row(t *testing.T, merchant string) row {
	t.Helper()
	var got row
	err := r.db.Owner.QueryRow(context.Background(), `select status, coalesce(tx_hash, ''), nonce, payout_minor from payouts
		where merchant_id = $1 and business_date = $2::date`, merchant, day).Scan(&got.status, &got.txHash, &got.nonce, &got.payout)
	if err != nil {
		t.Fatalf("payout of %s: %v", merchant, err)
	}
	return got
}

func (r *rig) rows(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.db.Owner.QueryRow(context.Background(), "select count(*) from payouts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// walletNonce counts the wallet's transactions, pending ones included: each is one transfer.
func (r *rig) walletNonce(t *testing.T) uint64 {
	t.Helper()
	n, err := r.anvil.Client.PendingNonceAt(context.Background(), r.wallet)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *rig) wantPaid(t *testing.T, to common.Address, cents int64) {
	t.Helper()
	if got, want := r.anvil.BalanceOf(to), usdc.BaseFromCents(cents); got != want {
		t.Errorf("%s holds %d base units, want %d", to, got, want)
	}
}

// shopCapture is a capture of $100.00 with $1.80 interchange: fee 50, payout 9770.
var shopCapture = networksimtest.Record{Merchant: shop, LifecycleID: "202612050000042", Kind: "purchase", AmountMinor: 10000, InterchangeMinor: 180}

func TestPayer_SettledDay_OneConfirmedTransferToTheMerchant(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	p := r.payer(bothPaid)
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	got := r.row(t, shop)
	if got.status != "confirmed" || got.payout != 9770 {
		t.Fatalf("payout %+v, want confirmed 9770", got)
	}
	receipt, err := r.anvil.Client.TransactionReceipt(context.Background(), common.HexToHash(got.txHash))
	if err != nil || receipt.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("the stored hash has no successful receipt: %v", err)
	}
	r.wantPaid(t, shopWallet, 9770)
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1", n)
	}
}

func TestPayer_DayNotSettled_NoPayoutRow(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.CloseDay(t, r.db, day, shopCapture)
	tick(t, r.payer(bothPaid))
	if n := r.rows(t); n != 0 {
		t.Fatalf("%d payouts for a day not settled, want 0", n)
	}
	if n := r.walletNonce(t); n != 0 {
		t.Errorf("wallet nonce %d, want 0", n)
	}
}

func TestPayer_DoubleTick_OneTransfer(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	p := r.payer(bothPaid)
	tick(t, p)
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	tick(t, p)
	if got := r.row(t, shop); got.status != "confirmed" || r.rows(t) != 1 {
		t.Fatalf("payout %+v of %d rows, want one confirmed", got, r.rows(t))
	}
	r.wantPaid(t, shopWallet, 9770)
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1", n)
	}
}

func TestPayer_CrashAfterStoreBeforeSend_OneTransfer(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	if _, err := r.payer(bothPaid).Store(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.row(t, shop); got.status != "pending" || got.txHash == "" || r.walletNonce(t) != 0 {
		t.Fatalf("after the store: %+v, wallet nonce %d; want pending with its hash and nothing sent", got, r.walletNonce(t))
	}
	restarted := r.payer(bothPaid)
	tick(t, restarted)
	tick(t, restarted)
	r.anvil.Mine(10)
	tick(t, restarted)
	if got := r.row(t, shop); got.status != "confirmed" {
		t.Fatalf("payout %+v, want confirmed", got)
	}
	r.wantPaid(t, shopWallet, 9770)
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1", n)
	}
}

func TestPayer_CrashAfterBroadcastBeforeMark_OneTransfer(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	if _, err := r.payer(bothPaid).Store(context.Background()); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := r.db.Owner.QueryRow(context.Background(), "select raw_tx from payouts where merchant_id = $1", shop).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored types.Transaction
	if err := stored.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if err := r.anvil.Client.SendTransaction(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	restarted := r.payer(bothPaid)
	tick(t, restarted)
	if got := r.row(t, shop); got.status != "sent" {
		t.Fatalf("payout %+v, want sent", got)
	}
	r.anvil.Mine(10)
	tick(t, restarted)
	if got := r.row(t, shop); got.status != "confirmed" || got.txHash != stored.Hash().Hex() {
		t.Fatalf("payout %+v, want confirmed under the broadcast hash %s", got, stored.Hash().Hex())
	}
	r.wantPaid(t, shopWallet, 9770)
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1", n)
	}
}

func TestPayer_AfterStoreHook_FiresAfterCommitBeforeBroadcast(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	p := r.payer(bothPaid)
	var fired []string
	p.AfterStore = func(key string) {
		fired = append(fired, key)
		got := r.row(t, shop) // read from another connection: only a committed row is visible
		if got.status != "pending" || got.txHash == "" {
			t.Errorf("in the hook the payout is %+v, want pending with its hash", got)
			return
		}
		if _, _, err := r.anvil.Client.TransactionByHash(context.Background(), common.HexToHash(got.txHash)); !errors.Is(err, ethereum.NotFound) {
			t.Errorf("in the hook the transfer is already on the node (err %v)", err)
		}
	}
	tick(t, p)
	if len(fired) != 1 || fired[0] != "payout:"+shop+":"+day {
		t.Fatalf("hook fired for %v, want once for the shop's key", fired)
	}
	tick(t, p)
	if len(fired) != 1 {
		t.Errorf("hook fired again on a later tick: %v", fired)
	}
}

func TestPayer_ConcurrentTicks_OneRowAndOneTransferPerMerchant(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture,
		networksimtest.Record{Merchant: grocer, LifecycleID: "202612050000043", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63})
	payers := []*payout.Payer{r.payer(bothPaid), r.payer(bothPaid)}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := payers[i%2].Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	r.anvil.Mine(10)
	tick(t, payers[0])
	if n := r.rows(t); n != 2 {
		t.Fatalf("%d payout rows, want 2", n)
	}
	for _, m := range []string{shop, grocer} {
		if got := r.row(t, m); got.status != "confirmed" {
			t.Errorf("%s payout %+v, want confirmed", m, got)
		}
	}
	r.wantPaid(t, shopWallet, 9770)
	r.wantPaid(t, grocerWallet, 5000-63-25)
	if n := r.walletNonce(t); n != 2 {
		t.Errorf("wallet nonce %d, want 2", n)
	}
}

func TestPayer_TwoMerchantsOneDay_ConsecutiveNonces(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture,
		networksimtest.Record{Merchant: grocer, LifecycleID: "202612050000043", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63})
	p := r.payer(bothPaid)
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	nonces := map[int64]bool{}
	for _, m := range []string{shop, grocer} {
		got := r.row(t, m)
		if got.status != "confirmed" || got.nonce == nil {
			t.Fatalf("%s payout %+v, want confirmed with a nonce", m, got)
		}
		nonces[*got.nonce] = true
	}
	if !nonces[0] || !nonces[1] {
		t.Errorf("nonces %v, want 0 and 1", nonces)
	}
	r.wantPaid(t, shopWallet, 9770)
	r.wantPaid(t, grocerWallet, 4912)
	if n := r.walletNonce(t); n != 2 {
		t.Errorf("wallet nonce %d, want 2", n)
	}
}

func TestPayer_NoAddress_RecordedAndNotSent(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day, shopCapture,
		networksimtest.Record{Merchant: grocer, LifecycleID: "202612050000043", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 63})
	p := r.payer(map[string]common.Address{shop: shopWallet})
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	if got := r.row(t, grocer); got.status != "no_address" || got.txHash != "" || got.nonce != nil || got.payout != 4912 {
		t.Fatalf("grocer payout %+v, want no_address 4912 with no transfer", got)
	}
	if got := r.row(t, shop); got.status != "confirmed" {
		t.Errorf("shop payout %+v, want confirmed", got)
	}
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1 (the shop only)", n)
	}
}

func TestPayer_NothingDue_RecordedAndNotSent(t *testing.T) {
	r := newRig(t, 1_000_000)
	// 200 captured, 199 interchange, 1 fee: exactly zero due.
	networksimtest.SettleDay(t, r.db, day, networksimtest.Record{Merchant: shop, LifecycleID: "202612050000042", Kind: "purchase", AmountMinor: 200, InterchangeMinor: 199})
	tick(t, r.payer(bothPaid))
	if got := r.row(t, shop); got.status != "nothing_due" || got.txHash != "" || got.payout != 0 {
		t.Fatalf("payout %+v, want nothing_due 0 with no transfer", got)
	}
	if n := r.walletNonce(t); n != 0 {
		t.Errorf("wallet nonce %d, want 0", n)
	}
}

func TestPayer_Reverted_FinalAndNotResent(t *testing.T) {
	r := newRig(t, 100) // $1.00, less than the 9770 due
	networksimtest.SettleDay(t, r.db, day, shopCapture)
	p := r.payer(bothPaid)
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	if got := r.row(t, shop); got.status != "reverted" {
		t.Fatalf("payout %+v, want reverted", got)
	}
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	if got := r.row(t, shop); got.status != "reverted" {
		t.Errorf("payout %+v after more ticks, want still reverted", got)
	}
	if n := r.walletNonce(t); n != 1 {
		t.Errorf("wallet nonce %d, want 1: a reverted payout is never resent", n)
	}
	r.wantPaid(t, shopWallet, 0)
}

func TestPayer_ForcePostsPayNoMerchant(t *testing.T) {
	r := newRig(t, 1_000_000)
	networksimtest.SettleDay(t, r.db, day,
		networksimtest.Record{LifecycleID: "202612050000099", Kind: "purchase", AmountMinor: 5000, InterchangeMinor: 90},
		shopCapture)
	p := r.payer(bothPaid)
	tick(t, p)
	r.anvil.Mine(10)
	tick(t, p)
	if n := r.rows(t); n != 1 {
		t.Fatalf("%d payout rows, want 1 (the shop's; the force post has no merchant)", n)
	}
	if got := r.row(t, shop); got.status != "confirmed" || got.payout != 9770 {
		t.Fatalf("shop payout %+v, want confirmed 9770 (its own capture only)", got)
	}
	r.wantPaid(t, shopWallet, 9770)
}
