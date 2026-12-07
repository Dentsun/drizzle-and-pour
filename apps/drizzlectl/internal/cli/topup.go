package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

const (
	defaultChainRPC    = "http://127.0.0.1:8545"
	defaultUSDCAddress = "0x5FbDB2315678afecb367f032d93F642f64180aa3" // the first deployment from Anvil's first account
	localChainID       = 31337
	topUpWithin        = 30 * time.Second
)

var (
	etherInWei = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	gasFloor   = etherInWei                                    // below this, treasury gets gas
	gasFill    = new(big.Int).Mul(big.NewInt(100), etherInWei) // what it is set to
)

// topUp mints MockUSDC to treasury's address on the local chain and gives treasury gas for its sweeps. It only mints:
// the mint is a Transfer from the zero address, which treasury's scanner posts as capital once (ADR 0072), so posting
// here as well would count it twice. A mint is not idempotent, so repeating a command that failed after the mint adds
// the amount again.
func (a *app) topUp(ctx context.Context, args []string) error {
	var amount string
	if _, err := flags("treasury topup", args, []string{"amount"}, func(fs *flag.FlagSet) { fs.StringVar(&amount, "amount", "", "") }); err != nil {
		return err
	}
	cents, err := ParseAmount(amount)
	if err != nil {
		return usageError{"treasury topup: " + err.Error()}
	}
	if cents == 0 || cents > math.MaxInt64/usdc.BaseUnitsPerCent {
		return usageError{"treasury topup: the amount must be above zero and below 900 trillion dollars"}
	}
	tokenHex := a.env("DRIZZLE_USDC_ADDRESS", defaultUSDCAddress)
	if !common.IsHexAddress(tokenHex) {
		return usageError{"treasury topup: DRIZZLE_USDC_ADDRESS is not an address"}
	}
	token := common.HexToAddress(tokenHex)

	rpcURL := a.env("DRIZZLE_CHAIN_RPC_URL", defaultChainRPC)
	ctx, cancel := context.WithTimeout(ctx, topUpWithin)
	defer cancel()
	node, err := rpc.DialContext(ctx, rpcURL)
	if err != nil {
		return fmt.Errorf("chain RPC: %w", err)
	}
	defer node.Close()
	var chainID hexutil.Uint64
	if err := node.CallContext(ctx, &chainID, "eth_chainId"); err != nil {
		return fmt.Errorf("chain RPC: %w", err)
	}
	if chainID != localChainID {
		return fmt.Errorf("chain %d is not the local chain (%d): send from a capital-source wallet", uint64(chainID), localChainID)
	}

	// A call to an address with no code succeeds on Anvil, so without this a missing token would report a mint.
	var code hexutil.Bytes
	if err := node.CallContext(ctx, &code, "eth_getCode", token, "latest"); err != nil {
		return fmt.Errorf("chain RPC: %w", err)
	}
	if len(code) == 0 {
		return fmt.Errorf("no token is deployed at %s: deploy it first (the chain stack's token-deploy)", token)
	}

	b, err := a.balances(ctx)
	if err != nil {
		return err
	}
	if !common.IsHexAddress(b.GetTreasuryAddress()) {
		return errors.New("treasury returned no usable address")
	}
	treasury := common.HexToAddress(b.GetTreasuryAddress())

	if err := a.fundGas(ctx, node, treasury); err != nil {
		return err
	}
	base := usdc.BaseFromCents(cents)
	data, err := usdc.PackMint(treasury, base)
	if err != nil {
		return err
	}
	var accounts []common.Address
	if err := node.CallContext(ctx, &accounts, "eth_accounts"); err != nil || len(accounts) == 0 {
		return fmt.Errorf("the node has no unlocked account to send the mint from (%v)", err)
	}
	var hash common.Hash
	tx := map[string]any{"from": accounts[0], "to": token, "data": hexutil.Bytes(data)}
	if err := node.CallContext(ctx, &hash, "eth_sendTransaction", tx); err != nil {
		return fmt.Errorf("mint: %w", err)
	}
	if err := a.waitMined(ctx, ethclient.NewClient(node), hash); err != nil {
		return err
	}
	a.printf("treasury_address %s\nminted_base %d\nminted_usdc %s\ntx_hash %s\n", treasury, base, formatUSDC(base), hash)
	return nil
}

// fundGas gives treasury ether for gas on the local chain unless it already has enough, so a top-up never lowers a balance.
func (a *app) fundGas(ctx context.Context, node *rpc.Client, treasury common.Address) error {
	var have hexutil.Big
	if err := node.CallContext(ctx, &have, "eth_getBalance", treasury, "latest"); err != nil {
		return fmt.Errorf("treasury gas balance: %w", err)
	}
	if have.ToInt().Cmp(gasFloor) >= 0 {
		return nil
	}
	if err := node.CallContext(ctx, nil, "anvil_setBalance", treasury, (*hexutil.Big)(gasFill)); err != nil {
		return fmt.Errorf("anvil_setBalance: %w", err)
	}
	return nil
}

func (a *app) waitMined(ctx context.Context, client *ethclient.Client, hash common.Hash) error {
	for {
		receipt, err := client.TransactionReceipt(ctx, hash)
		switch {
		case err == nil && receipt.Status == types.ReceiptStatusSuccessful:
			return nil
		case err == nil:
			return fmt.Errorf("the mint %s reverted", hash)
		case !errors.Is(err, ethereum.NotFound):
			return fmt.Errorf("receipt of %s: %w", hash, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the mint %s was sent but not mined in time: %w", hash, ctx.Err())
		case <-time.After(a.Poll):
		}
	}
}
