package harness

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
)

// defaultUSDC is the first deployment from Anvil's first account, where the chain stack's token-deploy puts MockUSDC.
const defaultUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"

// TokenAddress is the mock token the stack runs against: DRIZZLE_USDC_ADDRESS, which Compose passes to the containers
// and the host processes inherit, else the first deployment from Anvil's first account.
func TokenAddress() common.Address {
	return common.HexToAddress(envOr("DRIZZLE_USDC_ADDRESS", defaultUSDC))
}

// TreasuryAddress reads treasury's address from its on-chain balances; treasury's key is created at its boot. A chain
// younger than the confirmation depth has no block to read at yet, so a refusal is retried for a minute.
func (s *Stack) TreasuryAddress(t testing.TB) common.Address {
	t.Helper()
	var addr string
	Eventually(t, "treasury reports its address", time.Minute, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		b, err := s.Treasury.GetOnChainBalances(ctx, &treasuryv1.GetOnChainBalancesRequest{})
		addr = b.GetTreasuryAddress()
		return err == nil && common.IsHexAddress(addr)
	})
	return common.HexToAddress(addr)
}

// DepositAddress returns the customer's deposit address, creating it and its key on the first call.
func (s *Stack) DepositAddress(t testing.TB, c Customer) *treasuryv1.GetDepositAddressResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Treasury.GetDepositAddress(ctx, &treasuryv1.GetDepositAddressRequest{AccountId: c.AccountID})
	if err != nil {
		t.Fatalf("treasury GetDepositAddress: %v", err)
	}
	return res
}

// LedgerPosted is the posted balance of every ledger account by code, in the account's normal direction, and whether the
// trial balance is zero (INV-2). An account with no entries is absent, so reading it gives 0.
func (s *Stack) LedgerPosted(t testing.TB) (posted map[string]int64, balanced bool) {
	t.Helper()
	tb := s.TrialBalance(t)
	return postedByCode(tb), tb.GetBalanced()
}

func postedByCode(tb *ledgerv1.TrialBalanceResponse) map[string]int64 {
	posted := make(map[string]int64, len(tb.GetAccounts()))
	for _, a := range tb.GetAccounts() {
		posted[a.GetAccountCode()] = a.GetPostedMinor()
	}
	return posted
}

// DrizzleCtl runs the operator CLI, built from source once per run, against this stack's treasury and chain, and returns
// what it printed. A failure fails the test with the CLI's output.
func (s *Stack) DrizzleCtl(t testing.TB, args ...string) string {
	t.Helper()
	s.ctl.once.Do(func() { s.ctl.bin, s.ctl.err = s.buildDrizzlectl() })
	if s.ctl.err != nil {
		t.Fatal(s.ctl.err)
	}
	var out bytes.Buffer
	cmd := exec.Command(s.ctl.bin, args...) //nolint:gosec // the binary this harness just built
	cmd.Env = append(os.Environ(), "DRIZZLE_TREASURY_TARGET="+treasuryAddr, "DRIZZLE_CHAIN_RPC_URL="+s.ChainURL, "DRIZZLE_USDC_ADDRESS="+TokenAddress().Hex())
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("drizzlectl %v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

func (s *Stack) buildDrizzlectl() (string, error) {
	root, err := repoRoot()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "drizzle-e2e-ctl-")
	if err != nil {
		return "", err
	}
	s.ctl.dir = dir
	bin := filepath.Join(dir, "drizzlectl")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, "./apps/drizzlectl/cmd/drizzlectl") //nolint:gosec // bin is under this run's own temporary directory
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("harness: go build drizzlectl: %w: %s", err, out)
	}
	return bin, nil
}
