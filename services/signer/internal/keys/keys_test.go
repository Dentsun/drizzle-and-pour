package keys_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/keys"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/signertest"
)

func TestSignTransaction_SenderIsTheKey(t *testing.T) {
	k := signertest.NewKeys()
	addr, err := k.GenerateKey("treasury")
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{0x44}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(31337), Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2), Gas: 21_000, To: &to, Value: new(big.Int)})
	signed, err := keys.SignTransaction(k, "treasury", tx)
	if err != nil {
		t.Fatal(err)
	}
	if from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(31337)), signed); err != nil || from != addr {
		t.Fatalf("sender = %s (%v), want %s", from, err, addr)
	}
}

func TestSignDigest_VIs27Or28(t *testing.T) {
	k := signertest.NewKeys()
	addr, err := k.GenerateKey("dep:a")
	if err != nil {
		t.Fatal(err)
	}
	digest := crypto.Keccak256Hash([]byte("authorization"))
	sig, err := keys.SignDigest(k, "dep:a", digest)
	if err != nil {
		t.Fatal(err)
	}
	if v := sig[64]; v != 27 && v != 28 {
		t.Fatalf("v = %d, want 27 or 28", v)
	}
	recoverable := append([]byte{}, sig...)
	recoverable[64] -= 27
	if pub, err := crypto.SigToPub(digest[:], recoverable); err != nil || crypto.PubkeyToAddress(*pub) != addr {
		t.Fatalf("signature does not recover to %s: %v", addr, err)
	}
}

func TestAddress_ReadsBackAnExistingKey(t *testing.T) {
	k := signertest.NewKeys()
	addr, err := k.GenerateKey("dep:b")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := keys.Address(k, "dep:b"); err != nil || got != addr {
		t.Fatalf("Address = %s (%v), want %s", got, err, addr)
	}
	if _, err := keys.Address(k, "dep:missing"); err == nil {
		t.Fatal("Address of a missing label succeeded")
	}
}
