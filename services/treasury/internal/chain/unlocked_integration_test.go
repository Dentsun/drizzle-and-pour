//go:build integration

package chain_test

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
)

// The mock ramp provider's address: Anvil's sixth dev account, the Compose default.
const providerAddress = "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc"

// Anvil answers eth_signTransaction with one hex string, the signed transaction's typed (EIP-2718) encoding.
func TestRamp_UnlockedSign_AnvilAnswersTypedHexString(t *testing.T) {
	a := anviltest.Start(t)
	var raw json.RawMessage
	err := a.Client.Client().CallContext(context.Background(), &raw, "eth_signTransaction", map[string]any{
		"from": a.Accounts[5], "to": a.Accounts[1], "type": "0x2", "chainId": hexutil.Uint64(anviltest.ChainID),
		"nonce": hexutil.Uint64(0), "gas": hexutil.Uint64(21_000), "maxFeePerGas": (*hexutil.Big)(big.NewInt(2_000_000_000)),
		"maxPriorityFeePerGas": (*hexutil.Big)(big.NewInt(1)), "value": "0x0", "input": "0x",
	})
	if err != nil {
		t.Fatal(err)
	}
	var b hexutil.Bytes
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("eth_signTransaction answered %s, want a hex string: %v", raw, err)
	}
	if len(b) == 0 || b[0] != types.DynamicFeeTxType {
		t.Fatalf("eth_signTransaction answered %s, want a type-2 encoding", raw)
	}
}

func TestRamp_UnlockedSign_SignsAsAnvilAccount5(t *testing.T) {
	a := anviltest.Start(t)
	token := a.DeployToken()
	provider := a.Accounts[5]
	if provider != common.HexToAddress(providerAddress) {
		t.Fatalf("Anvil account 5 is %s, want %s (the Compose default)", provider.Hex(), providerAddress)
	}
	a.SetBalanceOf(provider, 1_000_000)
	to := a.Accounts[1]
	data, err := usdc.PackTransfer(to, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	evm := chain.NewEVM(a.Client, token)
	maxFee, tip, err := evm.SuggestFees(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	asked := &types.DynamicFeeTx{
		ChainID: big.NewInt(anviltest.ChainID), Nonce: 0, Gas: 100_000, GasFeeCap: big.NewInt(maxFee), GasTipCap: big.NewInt(tip),
		To: &token, Value: new(big.Int), Data: data,
	}
	raw, err := evm.SignUnlocked(context.Background(), provider, asked)
	if err != nil {
		t.Fatal(err)
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(anviltest.ChainID)), tx)
	if err != nil || from != provider {
		t.Fatalf("signed by %s (%v), want %s", from.Hex(), err, provider.Hex())
	}
	if tx.Nonce() != 0 || tx.Gas() != 100_000 || *tx.To() != token || string(tx.Data()) != string(data) ||
		tx.GasFeeCap().Int64() != maxFee || tx.GasTipCap().Int64() != tip {
		t.Fatalf("signed %+v, want the asked transaction", tx)
	}
	if err := evm.Send(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if r := a.WaitReceipt(tx.Hash()); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("receipt status %d, want success", r.Status)
	}
	if got := a.BalanceOf(to); got != 1_000_000 {
		t.Fatalf("recipient holds %d, want 1000000", got)
	}
}
