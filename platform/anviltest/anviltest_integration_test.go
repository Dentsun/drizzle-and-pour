//go:build integration

package anviltest_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
)

var burn = common.HexToAddress("0x000000000000000000000000000000000000dEaD")

func sendOne(a *anviltest.Anvil) common.Hash {
	return a.Send(ethereum.CallMsg{From: a.Deployer, To: &burn, Value: big.NewInt(1)})
}

func requireNoReceipt(t *testing.T, a *anviltest.Anvil, hash common.Hash) {
	t.Helper()
	if _, err := a.Client.TransactionReceipt(context.Background(), hash); !errors.Is(err, ethereum.NotFound) {
		t.Fatalf("receipt of %s: err = %v, want not found", hash, err)
	}
}

func TestAnviltest_MiningOff_HoldsTx(t *testing.T) {
	a := anviltest.Start(t)
	a.SetAutomine(false)
	hash := sendOne(a)
	requireNoReceipt(t, a, hash)
	if _, pending, err := a.Client.TransactionByHash(context.Background(), hash); err != nil || !pending {
		t.Fatalf("TransactionByHash: pending = %v, err = %v; want pending", pending, err)
	}
	a.Mine(1)
	if receipt := a.WaitReceipt(hash); receipt.BlockNumber.Sign() == 0 {
		t.Fatal("transaction mined in the genesis block")
	}
}

func TestAnviltest_Reorg_DropsTx(t *testing.T) {
	a := anviltest.Start(t)
	hash := sendOne(a)
	mined := a.WaitReceipt(hash).BlockNumber
	a.Reorg(1)
	requireNoReceipt(t, a, hash)
	head, err := a.Client.BlockNumber(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if head != mined.Uint64() {
		t.Errorf("head = %d after a reorg of depth 1, want the same height %d", head, mined)
	}
	a.Mine(1)
	requireNoReceipt(t, a, hash)
}

func TestAnviltest_SnapshotRevert(t *testing.T) {
	a := anviltest.Start(t)
	snap := a.Snapshot()
	hash := sendOne(a)
	a.WaitReceipt(hash)
	a.Revert(snap)
	requireNoReceipt(t, a, hash)
}

func TestAnviltest_DropTx_RemovesFromPool(t *testing.T) {
	a := anviltest.Start(t)
	a.SetAutomine(false)
	hash := sendOne(a)
	a.DropTx(hash)
	a.Mine(1)
	requireNoReceipt(t, a, hash)
}

func TestAnviltest_ImpersonateAndSetBalance(t *testing.T) {
	a := anviltest.Start(t)
	who := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	a.SetBalance(who, big.NewInt(1e18))
	a.Impersonate(who)
	a.WaitReceipt(a.Send(ethereum.CallMsg{From: who, To: &burn, Value: big.NewInt(1)}))
	if bal, err := a.Client.BalanceAt(context.Background(), burn, nil); err != nil || bal.Sign() == 0 {
		t.Fatalf("burn balance = %v, err = %v", bal, err)
	}
}

func TestAnviltest_SetNextBaseFee(t *testing.T) {
	a := anviltest.Start(t)
	a.SetNextBaseFee(big.NewInt(7_000_000_000))
	a.Mine(1)
	head, err := a.Client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if head.BaseFee.Int64() != 7_000_000_000 {
		t.Fatalf("base fee = %s, want 7000000000", head.BaseFee)
	}
}

func TestAnviltest_DeployToken_AtComposeAddress(t *testing.T) {
	a := anviltest.Start(t)
	token := a.DeployToken()
	if want := common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3"); token != want {
		t.Fatalf("deployed at %s, want the default address %s", token, want)
	}
	holder := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	a.Mint(holder, 10_004_999)
	if got := a.BalanceOf(holder); got != 10_004_999 {
		t.Fatalf("balance = %d, want 10004999", got)
	}
}

// An off-ledger outflow without a transaction: the balance moves, no Transfer log is written and no nonce is used.
func TestSetBalanceOf_WritesTheBalanceSlotOnly(t *testing.T) {
	a := anviltest.Start(t)
	a.DeployToken()
	holder := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	a.Mint(holder, 5_000_000)
	head, err := a.Client.BlockNumber(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	a.SetBalanceOf(holder, 4_000_000)
	if got := a.BalanceOf(holder); got != 4_000_000 {
		t.Fatalf("balance = %d, want 4000000", got)
	}
	a.Mine(1)
	logs, err := a.Client.FilterLogs(context.Background(), ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(head + 1), Addresses: []common.Address{a.Token}})
	if err != nil || len(logs) != 0 {
		t.Fatalf("logs %v err %v, want no token event", logs, err)
	}
	a.SetBalanceOf(holder, 5_000_000)
	if got := a.BalanceOf(holder); got != 5_000_000 {
		t.Fatalf("balance after the restore = %d, want 5000000", got)
	}
}

func TestAttach_SharesTheChainAndTokenOfAnotherClient(t *testing.T) {
	owner := anviltest.Start(t)
	token := owner.DeployToken()
	other := anviltest.Attach(t, owner.URL, token)
	if len(other.Accounts) < 2 || other.Deployer != other.Accounts[0] || other.Deployer != owner.Deployer {
		t.Fatalf("attached accounts %v, deployer %s: want the node's unlocked accounts, the first being the deployer %s", other.Accounts, other.Deployer, owner.Deployer)
	}
	holder := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	other.Mint(holder, 12_345)
	if got := owner.BalanceOf(holder); got != 12_345 {
		t.Fatalf("balance seen by the starter = %d, want the 12345 minted through the attached client", got)
	}
}
