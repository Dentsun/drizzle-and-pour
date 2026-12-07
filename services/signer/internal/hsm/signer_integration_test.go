//go:build softhsm && integration

package hsm

import (
	"context"
	"crypto/rand"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/keys"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/policy"
)

// These tests sign through the signer's own path (policy, then keys over this HSM) and submit to the Compose Anvil,
// where make test-int-signer has deployed the token at the default address.

const defaultUSDCAddress = "0x5FbDB2315678afecb367f032d93F642f64180aa3"

type chain struct {
	rpc     *rpc.Client
	client  *ethclient.Client
	chainID *big.Int
	token   common.Address
	minter  common.Address
	policy  policy.Config
}

func dialChain(ctx context.Context, t *testing.T, recipients ...common.Address) chain {
	t.Helper()
	rpcClient, err := rpc.DialContext(ctx, env(t, "DRIZZLE_ANVIL_URL"))
	if err != nil {
		t.Fatal(err)
	}
	c := chain{rpc: rpcClient, client: ethclient.NewClient(rpcClient), token: common.HexToAddress(defaultUSDCAddress)}
	t.Cleanup(c.client.Close)
	if v := os.Getenv("DRIZZLE_USDC_ADDRESS"); v != "" {
		c.token = common.HexToAddress(v)
	}
	if c.chainID, err = c.client.ChainID(ctx); err != nil {
		t.Fatal(err)
	}
	if code, err := c.client.CodeAt(ctx, c.token, nil); err != nil || len(code) == 0 {
		t.Fatalf("no token at %s (%v): run this through make test-int-signer, which deploys it", c.token, err)
	}
	// Anvil's unlocked account 0 deployed the token and sends the mints, so no key is written here.
	var accounts []common.Address
	if err := rpcClient.CallContext(ctx, &accounts, "eth_accounts"); err != nil || len(accounts) == 0 {
		t.Fatalf("eth_accounts = %v, %v", accounts, err)
	}
	c.minter = accounts[0]
	allowed := map[common.Address]bool{}
	for _, r := range recipients {
		allowed[r] = true
	}
	c.policy = policy.Config{Domain: usdc.NewDomain(c.chainID.Int64(), c.token), Recipients: allowed, CapBase: usdc.BaseFromCents(1_000_000)}
	return c
}

func (c chain) fund(ctx context.Context, t *testing.T, addr common.Address) {
	t.Helper()
	oneEth := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(1e9))
	if err := c.rpc.CallContext(ctx, nil, "anvil_setBalance", addr, (*hexutil.Big)(oneEth)); err != nil {
		t.Fatal(err)
	}
}

func (c chain) mint(ctx context.Context, t *testing.T, to common.Address, base int64) {
	t.Helper()
	data, err := usdc.PackMint(to, base)
	if err != nil {
		t.Fatal(err)
	}
	var hash common.Hash
	if err := c.rpc.CallContext(ctx, &hash, "eth_sendTransaction", map[string]any{"from": c.minter, "to": c.token, "data": hexutil.Bytes(data)}); err != nil {
		t.Fatal(err)
	}
	if r := waitReceipt(ctx, t, c.client, hash); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("mint status = %d", r.Status)
	}
}

func (c chain) balance(ctx context.Context, t *testing.T, owner common.Address) int64 {
	t.Helper()
	out, err := c.client.CallContract(ctx, ethereum.CallMsg{To: &c.token, Data: usdc.PackBalanceOf(owner)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := usdc.UnpackBalance(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sign builds a request as treasury will, has policy allow it and the HSM sign it, then submits it and waits.
func (c chain) sign(ctx context.Context, t *testing.T, mod *Module, label string, from, to common.Address, data []byte) *types.Receipt {
	t.Helper()
	nonce, err := c.client.PendingNonceAt(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	head, err := c.client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tip := int64(1_000_000_000)
	req := &signerv1.SignTransactionRequest{
		IdempotencyKey: label + ":1", KeyLabel: label, ChainId: c.chainID.Uint64(), Nonce: nonce, To: to.Hex(), Data: data,
		GasLimit: 200_000, MaxFeePerGas: 2*head.BaseFee.Int64() + tip, MaxPriorityFeePerGas: tip,
	}
	tx, reason := c.policy.Transaction(&policy.Key{Address: from, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_TREASURY}, req)
	if reason != signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED {
		t.Fatalf("policy refused: %s", reason)
	}
	signed, err := keys.SignTransaction(mod, label, tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.client.SendTransaction(ctx, signed); err != nil {
		t.Fatal(err)
	}
	return waitReceipt(ctx, t, c.client, signed.Hash())
}

func randomAddress(t *testing.T) common.Address {
	t.Helper()
	var a common.Address
	if _, err := rand.Read(a[:]); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSignerHSM_TransferMinedOnAnvil(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	recipient := randomAddress(t)
	c := dialChain(ctx, t, recipient)
	mod, label, treasury := openWithKey(t)
	c.fund(ctx, t, treasury)
	c.mint(ctx, t, treasury, 1_000_000)

	data, err := usdc.PackTransfer(recipient, 600_000)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.sign(ctx, t, mod, label, treasury, c.token, data); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("transfer status = %d", r.Status)
	}
	if got, left := c.balance(ctx, t, recipient), c.balance(ctx, t, treasury); got != 600_000 || left != 400_000 {
		t.Fatalf("recipient %d, treasury %d; want 600000 and 400000", got, left)
	}
}

func TestSignerHSM_AuthorizationAcceptedByToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := dialChain(ctx, t)
	mod, treasuryLabel, treasury := openWithKey(t)
	depositLabel := treasuryLabel + "-dep"
	deposit, err := mod.GenerateKey(depositLabel)
	if err != nil {
		t.Fatal(err)
	}
	c.fund(ctx, t, treasury)
	c.mint(ctx, t, deposit, 10_004_999)

	nonce := crypto.Keccak256Hash([]byte("sweep:" + depositLabel))
	digest, reason := c.policy.Authorization(&policy.Key{Address: deposit, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT}, &treasury,
		&signerv1.SignTransferAuthorizationRequest{
			IdempotencyKey: depositLabel + ":1", KeyLabel: depositLabel, From: deposit.Hex(), To: treasury.Hex(),
			ValueBase: 10_004_999, ValidBefore: 4_000_000_000, Nonce: nonce[:],
		})
	if reason != signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED {
		t.Fatalf("policy refused: %s", reason)
	}
	raw, err := keys.SignDigest(mod, depositLabel, digest)
	if err != nil {
		t.Fatal(err)
	}
	data, err := usdc.PackTransferWithAuthorization(
		usdc.Authorization{From: deposit, To: treasury, Value: 10_004_999, ValidBefore: 4_000_000_000, Nonce: nonce},
		usdc.Signature{V: raw[64], R: common.BytesToHash(raw[:32]), S: common.BytesToHash(raw[32:64])})
	if err != nil {
		t.Fatal(err)
	}
	// Treasury submits the sweep and pays the gas.
	if r := c.sign(ctx, t, mod, treasuryLabel, treasury, c.token, data); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("sweep status = %d", r.Status)
	}
	if got, left := c.balance(ctx, t, treasury), c.balance(ctx, t, deposit); got != 10_004_999 || left != 0 {
		t.Fatalf("treasury %d, deposit %d; want 10004999 and 0", got, left)
	}
}

func TestSignerHSM_CancelSelfTransferMined(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := dialChain(ctx, t)
	mod, label, treasury := openWithKey(t)
	c.fund(ctx, t, treasury)
	before, err := c.client.NonceAt(ctx, treasury, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.sign(ctx, t, mod, label, treasury, treasury, nil); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("cancel status = %d", r.Status)
	}
	if after, err := c.client.NonceAt(ctx, treasury, nil); err != nil || after != before+1 {
		t.Fatalf("nonce %d -> %d (%v), want one step", before, after, err)
	}
}
