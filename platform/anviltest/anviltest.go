// Package anviltest starts a private Anvil for one test (ADR 0071) and exposes the controls a chain test needs: mining
// on demand, snapshots, reorgs and the base fee. Each Anvil has its own chain, so tests never see each other's blocks
// and can run in parallel. It starts with automine on; DeployToken and Mint wait for a receipt, so call them before
// SetAutomine(false).
package anviltest

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Image is the only place a test names the Foundry image. Keep it equal to deploy/compose/compose.chain.yml and
// contracts/Dockerfile (TestImage_MatchesComposeAndDockerfile checks both).
const Image = "ghcr.io/foundry-rs/foundry:v1.10.1"

// ChainID is Anvil's default, and the one Compose uses.
const ChainID = 31337

// Anvil is one running private chain.
type Anvil struct {
	URL    string
	RPC    *rpc.Client
	Client *ethclient.Client
	// Deployer is Anvil's first unlocked account. Its first transaction deploys the token to the default address.
	Deployer common.Address
	// Accounts are the node's unlocked accounts, Deployer first.
	Accounts []common.Address
	// Token is set by DeployToken, or given to Attach.
	Token common.Address

	t *testing.T
}

// Start runs Anvil until the test ends.
func Start(t *testing.T) *Anvil {
	t.Helper()
	ctx := context.Background()
	ctr, err := testcontainers.Run(ctx, Image,
		testcontainers.WithEntrypoint("anvil"),
		testcontainers.WithCmd("--host", "0.0.0.0", "--chain-id", fmt.Sprint(ChainID)),
		testcontainers.WithExposedPorts("8545/tcp"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("8545/tcp").WithStartupTimeout(60*time.Second)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start anvil: %v", err)
	}
	endpoint, err := ctr.PortEndpoint(ctx, "8545/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	return connect(t, endpoint)
}

// Attach controls an Anvil that is already running, such as the Compose stack's, instead of starting a private one.
// token is the MockUSDC deployed there (the default address on a fresh Compose chain). Nothing is stopped with the test.
func Attach(t *testing.T, url string, token common.Address) *Anvil {
	t.Helper()
	a := connect(t, url)
	a.Token = token
	return a
}

func connect(t *testing.T, endpoint string) *Anvil {
	t.Helper()
	client, err := rpc.DialContext(context.Background(), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	a := &Anvil{URL: endpoint, RPC: client, Client: ethclient.NewClient(client), t: t}
	a.call(&a.Accounts, "eth_accounts")
	if len(a.Accounts) == 0 {
		t.Fatal("anvil has no unlocked account")
	}
	a.Deployer = a.Accounts[0]
	return a
}

func (a *Anvil) call(result any, method string, args ...any) {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.RPC.CallContext(ctx, result, method, args...); err != nil {
		a.t.Fatalf("%s: %v", method, err)
	}
}

// SetAutomine turns mining on every transaction on or off. Off, a transaction waits in the pool until Mine.
func (a *Anvil) SetAutomine(on bool) {
	a.t.Helper()
	a.call(nil, "evm_setAutomine", on)
}

// Mine mines n blocks, with the pool's transactions in the first.
func (a *Anvil) Mine(n uint64) {
	a.t.Helper()
	a.call(nil, "anvil_mine", hexutil.Uint64(n))
}

// Snapshot saves the chain's state and returns the id Revert takes.
func (a *Anvil) Snapshot() string {
	a.t.Helper()
	var id string
	a.call(&id, "evm_snapshot")
	return id
}

// Revert returns the chain to a snapshot. The snapshot and every later one are gone afterwards.
func (a *Anvil) Revert(id string) {
	a.t.Helper()
	var ok bool
	a.call(&ok, "evm_revert", id)
	if !ok {
		a.t.Fatalf("evm_revert %s: unknown snapshot", id)
	}
}

// Reorg replaces the newest depth blocks with empty ones: their transactions leave the chain and are not replayed.
func (a *Anvil) Reorg(depth int) {
	a.t.Helper()
	a.call(nil, "anvil_reorg", depth, []any{})
}

// SetNextBaseFee sets the base fee of the next block, in wei.
func (a *Anvil) SetNextBaseFee(wei *big.Int) {
	a.t.Helper()
	a.call(nil, "anvil_setNextBlockBaseFeePerGas", (*hexutil.Big)(wei))
}

// Impersonate lets Send submit transactions from any address without its key.
func (a *Anvil) Impersonate(addr common.Address) {
	a.t.Helper()
	a.call(nil, "anvil_impersonateAccount", addr)
}

// SetBalance sets an account's ether balance, in wei.
func (a *Anvil) SetBalance(addr common.Address, wei *big.Int) {
	a.t.Helper()
	a.call(nil, "anvil_setBalance", addr, (*hexutil.Big)(wei))
}

// DropTx removes a pending transaction from the pool.
func (a *Anvil) DropTx(hash common.Hash) {
	a.t.Helper()
	a.call(nil, "anvil_dropTransaction", hash)
}

// Send submits a transaction from an unlocked or impersonated msg.From and returns its hash. Only From, To, Value,
// Gas and Data are used; Anvil fills in the rest.
func (a *Anvil) Send(msg ethereum.CallMsg) common.Hash {
	a.t.Helper()
	tx := map[string]any{"from": msg.From}
	if msg.To != nil {
		tx["to"] = msg.To
	}
	if msg.Value != nil {
		tx["value"] = (*hexutil.Big)(msg.Value)
	}
	if msg.Gas != 0 {
		tx["gas"] = hexutil.Uint64(msg.Gas)
	}
	if len(msg.Data) > 0 {
		tx["data"] = hexutil.Bytes(msg.Data)
	}
	var hash common.Hash
	a.call(&hash, "eth_sendTransaction", tx)
	return hash
}

// WaitReceipt is WaitMined for a transaction that must succeed.
func (a *Anvil) WaitReceipt(hash common.Hash) *types.Receipt {
	a.t.Helper()
	receipt := a.WaitMined(hash)
	if receipt.Status != types.ReceiptStatusSuccessful {
		a.t.Fatalf("transaction %s reverted", hash)
	}
	return receipt
}

// WaitMined polls until the transaction is mined, whatever its status, and fails the test on a timeout.
func (a *Anvil) WaitMined(hash common.Hash) *types.Receipt {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		receipt, err := a.Client.TransactionReceipt(ctx, hash)
		if err == nil {
			return receipt
		}
		if !errors.Is(err, ethereum.NotFound) {
			a.t.Fatalf("receipt of %s: %v", hash, err)
		}
		select {
		case <-ctx.Done():
			a.t.Fatalf("no receipt for %s: %v", hash, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
