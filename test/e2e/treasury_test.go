//go:build e2e

package e2e

import (
	"context"
	"math/big"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

const (
	// A deposit takes 10 blocks to be credited and 10 more for its sweep to post: a block a second, plus the scanner's and
	// Temporal's own steps. The bound only has to turn a stuck stage (no gas, no signer) into a failure well before the
	// binary's 15 minute timeout.
	chainWait = 3 * time.Minute

	tenUSDC      = 10_000_000  // base units, six decimals
	topUpBase    = 500_000_000 // 500.00 USDC
	topUpCents   = 50_000
	settleCents  = 100
	settleBase   = settleCents * usdc.BaseUnitsPerCent
	confirmDepth = 5 // blocks to let pass before a "once" check is repeated
)

// attachChain controls the stack's Anvil through the same helpers a private one has.
func attachChain(t *testing.T) *anviltest.Anvil {
	t.Helper()
	return anviltest.Attach(t, stack.ChainURL, harness.TokenAddress())
}

// giveGas puts 100 ether on an address. The HSM treasury key starts with none, and without gas its sweeps, settlements and
// cancels are never mined.
func giveGas(chain *anviltest.Anvil, addr common.Address) {
	chain.SetBalance(addr, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))
}

func head(t *testing.T, chain *anviltest.Anvil) uint64 {
	t.Helper()
	n, err := chain.Client.BlockNumber(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// waitBlocks lets n blocks pass, so a check that something happened once can be repeated after the scanner has had
// the chance to see it again.
func waitBlocks(t *testing.T, chain *anviltest.Anvil, n uint64) {
	t.Helper()
	target := head(t, chain) + n
	harness.Eventually(t, "the chain mines more blocks", time.Minute, func() bool { return head(t, chain) >= target })
}

// delta is how far a ledger account has moved since before was read.
func delta(t *testing.T, before map[string]int64, code string) int64 {
	t.Helper()
	after, _ := stack.LedgerPosted(t)
	return after[code] - before[code]
}

func wantBalancedLedger(t *testing.T) {
	t.Helper()
	if _, balanced := stack.LedgerPosted(t); !balanced {
		t.Error("the trial balance is not zero (INV-2)")
	}
}

// Wallet funding: 10 USDC sent from an Anvil account to a customer's deposit address is credited once as 1000 cents, swept
// to treasury, and posted as moved from deposit_usdc to treasury_usdc, so deposit_usdc ends where it began and treasury_usdc
// is up 1000. The deposit address ends at 0 and treasury holds the 10 USDC. Needs the signer (the HSM key signs the sweep).
func TestScenario_FundFromWallet(t *testing.T) {
	chain := attachChain(t)
	cust := stack.NewCustomer(t)
	dep := stack.DepositAddress(t, cust)
	if dep.GetLedgerAccountCode() != cust.LedgerKey {
		t.Fatalf("deposit address credits %q, want the customer's ledger account %q", dep.GetLedgerAccountCode(), cust.LedgerKey)
	}
	if again := stack.DepositAddress(t, cust); again.GetAddress() != dep.GetAddress() {
		t.Fatalf("a second request returned %s, want the same address %s", again.GetAddress(), dep.GetAddress())
	}
	deposit := common.HexToAddress(dep.GetAddress())
	treasury := stack.TreasuryAddress(t)
	giveGas(chain, treasury)

	before, _ := stack.LedgerPosted(t)
	treasuryBefore := chain.BalanceOf(treasury)

	wallet := chain.Accounts[1]
	chain.Mint(wallet, tenUSDC)
	data, err := usdc.PackTransfer(deposit, tenUSDC)
	if err != nil {
		t.Fatal(err)
	}
	chain.WaitReceipt(chain.Send(ethereum.CallMsg{From: wallet, To: &chain.Token, Data: data}))

	harness.Eventually(t, "the deposit is credited to the customer (10 confirmations)", chainWait, func() bool {
		return stack.Balance(t, cust).Posted == 1000
	})
	harness.Eventually(t, "the sweep is posted to treasury_usdc (10 more confirmations)", chainWait, func() bool {
		return delta(t, before, "treasury_usdc") == 1000
	})
	waitBlocks(t, chain, confirmDepth)

	wantBalance(t, cust, 1000, 0)
	if d := delta(t, before, "deposit_usdc"); d != 0 {
		t.Errorf("deposit_usdc moved by %d, want 0 (credited by the deposit, emptied by the sweep)", d)
	}
	if d := delta(t, before, "treasury_usdc"); d != 1000 {
		t.Errorf("treasury_usdc moved by %d, want 1000", d)
	}
	wantBalancedLedger(t)
	if got := chain.BalanceOf(deposit); got != 0 {
		t.Errorf("deposit address holds %d base units, want 0", got)
	}
	if got := chain.BalanceOf(treasury) - treasuryBefore; got != tenUSDC {
		t.Errorf("treasury gained %d base units, want %d", got, tenUSDC)
	}
}

// Top-up: drizzlectl only mints; treasury's scanner posts the capital, once. A mint is a transfer from the zero address,
// which the capital-source list makes capital: treasury_usdc up and equity_capital up by the same 50000 cents, and still
// by that much a few blocks later.
func TestScenario_TopUpPostsCapitalOnce(t *testing.T) {
	chain := attachChain(t)
	treasury := stack.TreasuryAddress(t)
	before, _ := stack.LedgerPosted(t)
	treasuryBefore := chain.BalanceOf(treasury)

	out := stack.DrizzleCtl(t, "treasury", "topup", "--amount", "500.00")
	if !strings.Contains(out, "minted_base 500000000") {
		t.Fatalf("topup printed %q, want minted_base 500000000", out)
	}

	harness.Eventually(t, "the capital is posted (10 confirmations)", chainWait, func() bool {
		return delta(t, before, "equity_capital") == topUpCents
	})
	waitBlocks(t, chain, confirmDepth)

	for _, code := range []string{"treasury_usdc", "equity_capital"} {
		if d := delta(t, before, code); d != topUpCents {
			t.Errorf("%s moved by %d, want %d, once", code, d, topUpCents)
		}
	}
	wantBalancedLedger(t)
	if got := chain.BalanceOf(treasury) - treasuryBefore; got != topUpBase {
		t.Errorf("treasury gained %d base units, want %d", got, topUpBase)
	}
}

func transfer(t *testing.T, key string) (*treasuryv1.Transfer, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := stack.Treasury.GetTransfer(ctx, &treasuryv1.GetTransferRequest{IntentKey: key})
	if status.Code(err) == codes.NotFound {
		return nil, false
	}
	if err != nil {
		t.Fatalf("treasury GetTransfer %s: %v", key, err)
	}
	return res.GetTransfer(), true
}

func sendSettlement(t *testing.T, date string, to common.Address) *treasuryv1.Transfer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := stack.Treasury.SendSettlement(ctx, &treasuryv1.SendSettlementRequest{IntentKey: "settlement:" + date, ToAddress: to.Hex(), AmountMinor: settleCents})
	if err != nil {
		t.Fatalf("treasury SendSettlement %s: %v", date, err)
	}
	return res.GetTransfer()
}

func waitTransfer(t *testing.T, key, wantStatus string) *treasuryv1.Transfer {
	t.Helper()
	var got *treasuryv1.Transfer
	harness.Eventually(t, "transfer "+key+" is "+wantStatus, chainWait, func() bool {
		tr, ok := transfer(t, key)
		got = tr
		return ok && tr.GetStatus() == wantStatus
	})
	return got
}

// allowedRecipient is the first address on the signer's allow-list: its environment value, else Anvil's account 4.
func allowedRecipient(chain *anviltest.Anvil) common.Address {
	if list := os.Getenv("DRIZZLE_SIGNER_ALLOWED_RECIPIENTS"); list != "" {
		return common.HexToAddress(strings.TrimSpace(strings.Split(list, ",")[0]))
	}
	return chain.Accounts[4]
}

// Settlement to a recipient the signer does not allow: the transfer is cancelled, its nonce is used by a zero-value
// transfer from treasury to itself (cancel:<key>), nothing moves to the stranger, and the next settlement, to an allowed
// address, confirms on the very next nonce. That settlement's USDC is put back afterwards, since no ledger entry pays it.
func TestScenario_SettlementToUnknownRecipient_NonceCancelled(t *testing.T) {
	chain := attachChain(t)
	treasury := stack.TreasuryAddress(t)
	giveGas(chain, treasury)

	before, _ := stack.LedgerPosted(t)
	chain.Mint(treasury, topUpBase)
	harness.Eventually(t, "the mint is posted as capital (10 confirmations)", chainWait, func() bool {
		return delta(t, before, "treasury_usdc") == topUpCents
	})
	treasuryBefore := chain.BalanceOf(treasury)

	stranger, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	strangerAddr := crypto.PubkeyToAddress(stranger.PublicKey)
	allowed := allowedRecipient(chain)
	// A settlement key is its date and a repeat returns the stored row, so a rerun on a stack that is still up needs dates
	// no earlier run used: a random day a few thousand years out, and the day after it.
	first := time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.IntN(1_000_000)) //nolint:gosec // a date for a test, not a secret
	refusedDate, nextDate := first.Format(time.DateOnly), first.AddDate(0, 0, 1).Format(time.DateOnly)

	sent := sendSettlement(t, refusedDate, strangerAddr)
	nonce := sent.GetNonce()
	if again := sendSettlement(t, refusedDate, strangerAddr); again.GetNonce() != nonce {
		t.Errorf("a repeat of the settlement has nonce %d, want the stored %d", again.GetNonce(), nonce)
	}

	refused := waitTransfer(t, "settlement:"+refusedDate, "cancelled")
	if refused.GetNonce() != nonce {
		t.Errorf("the refused transfer's nonce is %d, want %d", refused.GetNonce(), nonce)
	}
	cancel := waitTransfer(t, "cancel:settlement:"+refusedDate, "confirmed")
	if cancel.GetKind() != "cancel" || cancel.GetNonce() != nonce || cancel.GetAmountBase() != 0 || cancel.GetFrom() != cancel.GetTo() {
		t.Errorf("cancel transfer %+v, want a zero-value transfer from treasury to itself on nonce %d", cancel, nonce)
	}

	// Pour never posts this payment, so the chain would stay settleBase below the books and every later recon run on the
	// stack would see an asset break. Once it is paid, put it back with no transaction, as the off-ledger outflow does.
	t.Cleanup(func() {
		if tr, ok := transfer(t, "settlement:"+nextDate); ok && tr.GetStatus() == "confirmed" {
			chain.SetBalanceOf(treasury, chain.BalanceOf(treasury)+settleBase)
		}
	})
	next := sendSettlement(t, nextDate, allowed)
	if next.GetNonce() != nonce+1 {
		t.Errorf("the next settlement has nonce %d, want %d (the cancel used %d)", next.GetNonce(), nonce+1, nonce)
	}
	waitTransfer(t, "settlement:"+nextDate, "confirmed")

	if got := chain.BalanceOf(strangerAddr); got != 0 {
		t.Errorf("the unknown recipient holds %d base units, want 0", got)
	}
	if got := treasuryBefore - chain.BalanceOf(treasury); got != settleBase {
		t.Errorf("treasury paid out %d base units, want only the allowed settlement's %d", got, settleBase)
	}
	wantBalancedLedger(t)
}
