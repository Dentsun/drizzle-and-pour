package harness

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

func TestPostedByCode_IndexesBalancesByAccountCode(t *testing.T) {
	got := postedByCode(&ledgerv1.TrialBalanceResponse{Accounts: []*ledgerv1.Balance{
		{AccountCode: "treasury_usdc", PostedMinor: 1000},
		{AccountCode: "equity_capital", PostedMinor: 50000},
	}})
	if got["treasury_usdc"] != 1000 || got["equity_capital"] != 50000 || got["deposit_usdc"] != 0 || len(got) != 2 {
		t.Fatalf("postedByCode = %v, want the two accounts and 0 for an absent one", got)
	}
}

func TestTokenAddress_DefaultsToTheFirstDeployment(t *testing.T) {
	t.Setenv("DRIZZLE_USDC_ADDRESS", "")
	if got, want := TokenAddress(), common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3"); got != want {
		t.Fatalf("TokenAddress = %s, want %s", got, want)
	}
}
