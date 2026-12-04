//go:build softhsm && integration

package hsm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/miekg/pkcs11"
)

func env(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("%s is not set; run this through make test-int-signer", key)
	}
	return v
}

func waitReceipt(ctx context.Context, t *testing.T, client *ethclient.Client, hash common.Hash) *types.Receipt {
	t.Helper()
	for {
		receipt, err := client.TransactionReceipt(ctx, hash)
		if err == nil {
			return receipt
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no receipt for %s: %v", hash, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func openModule(t *testing.T) *Module {
	t.Helper()
	mod, err := Open(env(t, "DRIZZLE_HSM_LIB"), env(t, "DRIZZLE_HSM_TOKEN"), env(t, "DRIZZLE_HSM_PIN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mod.Close(); err != nil {
			t.Error(err)
		}
	})
	return mod
}

func openWithKey(t *testing.T) (*Module, string, common.Address) {
	t.Helper()
	mod := openModule(t)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	label := "test-key-" + hex.EncodeToString(suffix)
	addr, err := mod.GenerateKey(label)
	if err != nil {
		t.Fatal(err)
	}
	return mod, label, addr
}

func TestPrivateKeyIsNonExtractable(t *testing.T) {
	mod, label, _ := openWithKey(t)
	priv, err := mod.find(pkcs11.CKO_PRIVATE_KEY, label)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := mod.ctx.GetAttributeValue(mod.session, priv, []*pkcs11.Attribute{
		pkcs11.NewAttribute(pkcs11.CKA_SENSITIVE, nil),
		pkcs11.NewAttribute(pkcs11.CKA_EXTRACTABLE, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(attrs[0].Value) != 1 || attrs[0].Value[0] == 0 {
		t.Errorf("CKA_SENSITIVE = %x, want true", attrs[0].Value)
	}
	if len(attrs[1].Value) != 1 || attrs[1].Value[0] != 0 {
		t.Errorf("CKA_EXTRACTABLE = %x, want false", attrs[1].Value)
	}
	if value, err := mod.ctx.GetAttributeValue(mod.session, priv, []*pkcs11.Attribute{pkcs11.NewAttribute(pkcs11.CKA_VALUE, nil)}); err == nil && len(value[0].Value) > 0 {
		t.Errorf("CKA_VALUE is readable (%d bytes)", len(value[0].Value))
	}
}

func TestGenerateKeyRejectsDuplicateLabel(t *testing.T) {
	mod, label, addr := openWithKey(t)
	if _, err := mod.GenerateKey(label); err == nil {
		t.Fatal("second GenerateKey with the same label succeeded")
	}
	if _, err := mod.SignHash(label, common.Hash{1}); err != nil {
		t.Fatalf("original key unusable after rejected duplicate: %v", err)
	}
	if _, err := mod.GenerateKey(label + "-other"); err != nil {
		t.Fatalf("different label rejected (original %s): %v", addr, err)
	}
}

func TestClosedModuleReturnsErrors(t *testing.T) {
	mod, label, _ := openWithKey(t)
	if err := mod.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := mod.SignHash(label, common.Hash{1}); err == nil {
		t.Error("SignHash after Close succeeded")
	}
	if _, err := mod.GenerateKey(label + "-again"); err == nil {
		t.Error("GenerateKey after Close succeeded")
	}
	if err := mod.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestSoftHSMSignsForAnvil(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	mod, label, addr := openWithKey(t)
	t.Logf("HSM address %s", addr)

	rpcClient, err := rpc.DialContext(ctx, env(t, "DRIZZLE_ANVIL_URL"))
	if err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpcClient)
	defer client.Close()

	oneEth := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(1e9))
	if err := rpcClient.CallContext(ctx, nil, "anvil_setBalance", addr, (*hexutil.Big)(oneEth)); err != nil {
		t.Fatal(err)
	}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if chainID.Int64() != 31337 {
		t.Fatalf("chain id = %d, want 31337", chainID)
	}
	gasPrice, err := client.SuggestGasPrice(ctx)
	if err != nil {
		t.Fatal(err)
	}

	signer := types.NewEIP155Signer(chainID)
	to := common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	var high, low int
	for i := 0; i < 20; i++ {
		nonce, err := client.PendingNonceAt(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		tx := types.NewTransaction(nonce, to, big.NewInt(1), 21000, gasPrice, nil)
		hash := signer.Hash(tx)

		raw, pub, err := mod.signRaw(label, hash)
		if err != nil {
			t.Fatal(err)
		}
		if new(big.Int).SetBytes(raw[32:]).Cmp(new(big.Int).Rsh(crypto.S256().Params().N, 1)) > 0 {
			high++
		} else {
			low++
		}
		sig, err := ToEthereumSignature(raw, hash, pub)
		if err != nil {
			t.Fatalf("signature %d: %v", i, err)
		}
		signed, err := tx.WithSignature(signer, sig)
		if err != nil {
			t.Fatal(err)
		}
		if sender, err := types.Sender(signer, signed); err != nil || sender != addr {
			t.Fatalf("sender = %s (%v), want %s", sender, err, addr)
		}
		if err := client.SendTransaction(ctx, signed); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		receipt := waitReceipt(ctx, t, client, signed.Hash())
		if receipt.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("tx %s status = %d, want 1", signed.Hash(), receipt.Status)
		}
		t.Logf("tx %d: %s", i, signed.Hash())
	}
	t.Logf("raw signatures: %d high s, %d low s", high, low)
	if high == 0 || low == 0 {
		t.Fatalf("want both s halves in 20 signatures, got %d high and %d low", high, low)
	}

	// SignHash is the public path; one transfer through it proves the wrapper.
	nonce, err := client.PendingNonceAt(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewTransaction(nonce, to, big.NewInt(1), 21000, gasPrice, nil)
	sig, err := mod.SignHash(label, signer.Hash(tx))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := tx.WithSignature(signer, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SendTransaction(ctx, signed); err != nil {
		t.Fatal(err)
	}
	if receipt := waitReceipt(ctx, t, client, signed.Hash()); receipt.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("status = %d, want 1", receipt.Status)
	}
	t.Logf("final tx (cast tx target): %s", signed.Hash())
}
