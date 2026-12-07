package main

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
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

// The crash hook writes its marker before it exits, so the restarted process finds it and does not exit again.
func TestCrashOnce_ExitsOnceThenNever(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "crashed")
	exits := 0
	hook := crashOnce(marker, func(int) { exits++ })

	hook("settlement:2026-12-06")
	if exits != 1 {
		t.Fatalf("%d exits, want 1", exits)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("no marker after the crash: %v", err)
	}
	crashOnce(marker, func(int) { exits++ })("settlement:2026-12-07")
	if exits != 1 {
		t.Fatalf("%d exits after a restart with the marker in place, want still 1", exits)
	}
}
