package main

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

type nodeChain int64

func (n nodeChain) ChainID(context.Context) (*big.Int, error) { return big.NewInt(int64(n)), nil }

// The ramp starts only when the node itself reports Anvil's chain, and never with the treasury key as provider.
func TestRamp_Startup_NodeChainAndTreasuryChecked(t *testing.T) {
	provider, treasury := common.HexToAddress("0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc"), common.HexToAddress("0xaa")
	if err := checkRamp(context.Background(), nodeChain(31337), provider, treasury); err != nil {
		t.Fatalf("Anvil's chain: %v", err)
	}
	if err := checkRamp(context.Background(), nodeChain(1), provider, treasury); err == nil {
		t.Fatal("a node on chain 1 was accepted")
	}
	if err := checkRamp(context.Background(), nodeChain(31337), treasury, treasury); err == nil {
		t.Fatal("the treasury address as provider was accepted")
	}
}
