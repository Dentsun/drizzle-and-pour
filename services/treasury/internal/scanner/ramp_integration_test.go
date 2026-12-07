//go:build integration

package scanner_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// A provider transfer under one cent would end as dust if it were a deposit; a ramp row never does, and is never posted
// or swept.
func TestScanner_RampSender_NoPosting(t *testing.T) {
	f := setup(t)
	provider := f.Anvil.Accounts[5]
	f.scan.RampProvider = provider
	f.Anvil.SetBalanceOf(provider, 10_000_000)
	for _, base := range []int64{5_000, 2_500_000} {
		tx := f.SendToken(t, provider, f.Treasury, base)
		f.Anvil.Mine(9)
		f.tick(t)
		f.tick(t)
		d := f.DepositOf(t, tx)
		if d.Kind != "ramp" || d.Status != "confirmed" || d.Sender != provider.Hex() || d.AmountBase != base {
			t.Fatalf("row %+v, want a confirmed ramp of %d from %s, never dust", d, base, provider.Hex())
		}
	}
	if n := len(f.Ledger.Posts()); n != 0 {
		t.Fatalf("%d postings, want none: the Ramp workflow posts ramp_in", n)
	}
	if n := len(f.starter.Starts()); n != 0 {
		t.Fatalf("%d sweep starts, want none", n)
	}
}

// A mint comes from the zero address: it is capital whether the ramp is off or on, never a ramp.
func TestScanner_RampOff_MintStaysCapital(t *testing.T) {
	for _, provider := range []common.Address{{}, common.HexToAddress("0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")} {
		f := setup(t)
		f.scan.RampProvider = provider
		tx := f.Deposit(t, f.Treasury, 5_000_000_000)
		f.Anvil.Mine(9)
		f.tick(t)
		f.tick(t)
		d := f.DepositOf(t, tx)
		if d.Kind != "capital" || d.Status != "credited" {
			t.Fatalf("provider %s: row %+v, want credited capital", provider.Hex(), d)
		}
		f.requireOnePosting(t, "cap:"+ref(d), "capital", "treasury_usdc", "equity_capital", 500_000)
	}
}
