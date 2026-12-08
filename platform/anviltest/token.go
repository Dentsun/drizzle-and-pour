package anviltest

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

// compiled is the token's creation bytecode, built once per test binary.
var compiled struct {
	once     sync.Once
	bytecode []byte
	err      error
}

var hexOutput = regexp.MustCompile(`0x[0-9a-fA-F]+`)

// contractsDir is the repository's contracts/ folder, found from this file because go:embed cannot reach outside the package.
func contractsDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "contracts")
}

// buildTag names one build's image. Each build removes its own image when it ends (KeepImage is off), so the tag must
// not be one another build shares.
func buildTag() string { return uuid.NewString() }

// compileToken builds the same deploy stage of contracts/Dockerfile that Compose builds (it needs no forge-std
// submodule) and reads the creation bytecode out of it. Docker caches the layers that download solc and compile,
// so only the first run is slow; the image itself is removed with its container.
func compileToken() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ctr, err := testcontainers.Run(ctx, "",
		testcontainers.WithDockerfile(testcontainers.FromDockerfile{
			Context: contractsDir(),
			Repo:    "drizzle-anviltest-contracts",
			Tag:     buildTag(),
			// Without a target Docker builds the last stage, `test`, which needs the forge-std submodule.
			BuildOptionsModifier: func(o *client.ImageBuildOptions) { o.Target = "deploy" },
		}),
		testcontainers.WithEntrypoint("forge"),
		testcontainers.WithCmd("inspect", "src/MockUSDC.sol:MockUSDC", "bytecode"),
		testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(time.Minute)),
	)
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()
	if err != nil {
		return nil, fmt.Errorf("build token: %w", err)
	}
	logs, err := ctr.Logs(ctx)
	if err != nil {
		return nil, err
	}
	out, err := io.ReadAll(logs)
	if err != nil {
		return nil, err
	}
	hexCode := hexOutput.Find(out)
	if hexCode == nil {
		return nil, fmt.Errorf("forge inspect printed no bytecode: %q", out)
	}
	return hexutil.Decode(string(hexCode))
}

// DeployToken deploys MockUSDC from the deployer account. On a fresh Anvil the first deployment is at the address
// Compose and the DRIZZLE_USDC_ADDRESS default use. The source is compiled once per test binary.
func (a *Anvil) DeployToken() common.Address {
	a.t.Helper()
	compiled.once.Do(func() { compiled.bytecode, compiled.err = compileToken() })
	if compiled.err != nil {
		a.t.Fatal(compiled.err)
	}
	receipt := a.WaitReceipt(a.Send(ethereum.CallMsg{From: a.Deployer, Data: compiled.bytecode, Gas: 2_000_000}))
	a.Token = receipt.ContractAddress
	return a.Token
}

func (a *Anvil) requireToken() {
	a.t.Helper()
	if a.Token == (common.Address{}) {
		a.t.Fatal("anviltest: DeployToken first")
	}
}

// Mint creates base units of the token for to.
func (a *Anvil) Mint(to common.Address, base int64) {
	a.t.Helper()
	a.requireToken()
	data, err := usdc.PackMint(to, base)
	if err != nil {
		a.t.Fatal(err)
	}
	a.WaitReceipt(a.Send(ethereum.CallMsg{From: a.Deployer, To: &a.Token, Data: data}))
}

// balanceOfSlot is the storage slot of MockUSDC's balanceOf mapping (totalSupply is slot 0).
const balanceOfSlot = 1

// SetBalanceOf sets owner's token balance by writing the balanceOf mapping's storage: no transaction, no Transfer log,
// no nonce used. It is how a test makes the chain differ from the books, and puts it back. The slot is checked against
// BalanceOf first, so a token with another layout fails the test instead of writing elsewhere.
func (a *Anvil) SetBalanceOf(owner common.Address, base int64) {
	a.t.Helper()
	a.requireToken()
	key := crypto.Keccak256Hash(common.LeftPadBytes(owner.Bytes(), 32), common.LeftPadBytes(big.NewInt(balanceOfSlot).Bytes(), 32))
	stored, err := a.Client.StorageAt(context.Background(), a.Token, key, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	if got, want := new(big.Int).SetBytes(stored), big.NewInt(a.BalanceOf(owner)); got.Cmp(want) != 0 {
		a.t.Fatalf("anviltest: storage slot %d of %s holds %s, not the balance %s: the token's layout changed", balanceOfSlot, owner, got, want)
	}
	a.call(nil, "anvil_setStorageAt", a.Token, key, common.BigToHash(big.NewInt(base)))
}

// BalanceOf reads a token balance in base units.
func (a *Anvil) BalanceOf(owner common.Address) int64 {
	a.t.Helper()
	a.requireToken()
	out, err := a.Client.CallContract(context.Background(), ethereum.CallMsg{To: &a.Token, Data: usdc.PackBalanceOf(owner)}, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	balance, err := usdc.UnpackBalance(out)
	if err != nil {
		a.t.Fatal(err)
	}
	return balance
}
