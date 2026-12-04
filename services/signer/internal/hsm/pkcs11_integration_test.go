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

func TestSoftHSMSignsForAnvil(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	mod, err := Open(env(t, "DRIZZLE_HSM_LIB"), env(t, "DRIZZLE_HSM_TOKEN"), env(t, "DRIZZLE_HSM_PIN"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := mod.Close(); err != nil {
			t.Error(err)
		}
	}()

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	label := "test-key-" + hex.EncodeToString(suffix)
	addr, err := mod.GenerateKey(label)
	if err != nil {
		t.Fatal(err)
	}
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
