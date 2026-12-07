//go:build integration

package cli

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
)

func TestTopUp_LocalChain_MintsToTreasury(t *testing.T) {
	a := anviltest.Start(t)
	a.DeployToken()
	treasury := common.HexToAddress(treasuryAddress)

	e := newEnv(t)
	e.treasury = &treasuryFake{}
	e.vars["DRIZZLE_CHAIN_RPC_URL"] = a.URL
	e.vars["DRIZZLE_USDC_ADDRESS"] = a.Token.Hex()
	if code := e.run("treasury", "topup", "--amount", "500.00"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := a.BalanceOf(treasury); got != 500_000_000 {
		t.Errorf("treasury holds %d base units, want 500000000", got)
	}
	gas, err := a.Client.BalanceAt(context.Background(), treasury, nil)
	if err != nil || gas.Cmp(new(big.Int)) == 0 {
		t.Errorf("treasury gas balance %v (%v), want it set so treasury can pay for sweeps", gas, err)
	}
	if !strings.Contains(e.out.String(), "minted_base 500000000") {
		t.Errorf("stdout %q, want the minted amount", e.out.String())
	}

	// A second top-up adds to the balance and leaves a gas balance that was already high alone.
	a.SetBalance(treasury, new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))
	if code := e.run("treasury", "topup", "--amount", "0.01"); code != 0 {
		t.Fatalf("second top-up exit %d: %s", code, e.err.String())
	}
	if got := a.BalanceOf(treasury); got != 500_010_000 {
		t.Errorf("treasury holds %d, want 500010000", got)
	}
	gas, _ = a.Client.BalanceAt(context.Background(), treasury, nil)
	if gas.Cmp(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))) != 0 {
		t.Errorf("a top-up lowered a gas balance of 1000 ether to %v", gas)
	}

	// No token at the address: refused before anything is sent, with the balance as it was.
	e.vars["DRIZZLE_USDC_ADDRESS"] = "0x00000000000000000000000000000000000000c0"
	if code := e.run("treasury", "topup", "--amount", "1.00"); code != 1 || !strings.Contains(e.err.String(), "no token is deployed") {
		t.Errorf("exit %d, stderr %q, want a refusal naming the missing token", code, e.err.String())
	}
	e.vars["DRIZZLE_USDC_ADDRESS"] = "not-an-address"
	if code := e.run("treasury", "topup", "--amount", "1.00"); code != 2 {
		t.Errorf("a malformed token address exited %d, want 2", code)
	}
	if got := a.BalanceOf(treasury); got != 500_010_000 {
		t.Errorf("treasury holds %d after refused top-ups, want 500010000", got)
	}
}
