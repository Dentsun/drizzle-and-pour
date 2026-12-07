//go:build integration

package chain_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
)

func TestTreasury_WrongTokenDomain_RefusesToStart(t *testing.T) {
	a := anviltest.Start(t)
	evm := chain.NewEVM(a.Client, a.DeployToken())
	err := chain.CheckTokenDomain(context.Background(), evm, "USDC", "1")
	if err == nil || !strings.Contains(err.Error(), `"1"`) || !strings.Contains(err.Error(), `"2"`) {
		t.Fatalf("configured USDC/1 against the USDC/2 token: %v, want an error naming both versions", err)
	}
	if err := chain.CheckTokenDomain(context.Background(), evm, "USDC", "2"); err != nil {
		t.Fatalf("configured USDC/2: %v", err)
	}
}
