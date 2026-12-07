package transfer

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
)

func transferLog(token, from, to common.Address, base int64) *types.Log {
	return &types.Log{Address: token, Topics: []common.Hash{usdc.TransferTopic(), common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
		Data: common.LeftPadBytes(big.NewInt(base).Bytes(), 32)}
}

func TestCheckTransferLog_Sweep_SenderIsTheAuthorizationsDepositAddress(t *testing.T) {
	token := common.HexToAddress("0x00000000000000000000000000000000000000cc")
	treasury := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	deposit := common.HexToAddress("0x00000000000000000000000000000000000000d1")
	in, err := SweepIntent("sweep:0xabc:0", treasury, token, usdc.Authorization{From: deposit, To: treasury, Value: 10_004_999}, usdc.Signature{V: 27}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if in.From != treasury || in.To != treasury || in.CallTo != token || in.AmountBase != 10_004_999 || in.GasLimit != tokenCallGas {
		t.Fatalf("intent %+v, want treasury to treasury through the token, the full amount", in)
	}
	row := db.Transfer{IntentKey: in.Key, Kind: in.Kind, FromAddress: treasury.Hex(), ToAddress: treasury.Hex(), AmountBase: in.AmountBase,
		CallTo: token.Hex(), CallData: in.CallData}
	if err := checkTransferLog(row, &types.Receipt{Logs: []*types.Log{transferLog(token, deposit, treasury, 10_004_999)}}); err != nil {
		t.Fatalf("the deposit address paying treasury: %v", err)
	}
	if err := checkTransferLog(row, &types.Receipt{Logs: []*types.Log{transferLog(token, treasury, treasury, 10_004_999)}}); err == nil {
		t.Fatal("treasury paying itself was accepted as the sweep")
	}
	if err := checkTransferLog(row, &types.Receipt{Logs: []*types.Log{transferLog(token, deposit, treasury, 10_000_000)}}); err == nil {
		t.Fatal("a sweep without the dust was accepted")
	}
}
