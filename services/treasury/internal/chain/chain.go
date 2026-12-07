// Package chain is treasury's only way to the chain: the Adapter interface and its EVM implementation over ethclient.
package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

// Adapter is what treasury needs from the chain. Block numbers are absolute heights; amounts are token base units.
type Adapter interface {
	// PendingNonce is the address's next nonce counting the pool; it seeds the nonces table on first use.
	PendingNonce(ctx context.Context, addr common.Address) (uint64, error)
	// NonceAt is the address's nonce after the given block.
	NonceAt(ctx context.Context, addr common.Address, block uint64) (uint64, error)
	// SuggestFees is the node's EIP-1559 fee cap and tip: maxFee = 2*baseFee + tip.
	SuggestFees(ctx context.Context) (maxFee, tip int64, err error)
	// Send submits a signed transaction. A transaction the node already has, or whose nonce is already used, counts as
	// sent and returns nil: the receipt lookup tells which one was mined.
	Send(ctx context.Context, raw []byte) error
	// Receipt is the transaction's receipt, or nil when it is not mined or its block is no longer canonical.
	Receipt(ctx context.Context, hash common.Hash) (*types.Receipt, error)
	// Head is the newest block number.
	Head(ctx context.Context) (uint64, error)
	// TokenBalance is the owner's token balance after the given block.
	TokenBalance(ctx context.Context, owner common.Address, block uint64) (int64, error)
	// BlockHeader is the canonical header at the given height.
	BlockHeader(ctx context.Context, block uint64) (*types.Header, error)
	// TransferLogs are the token's Transfer logs to any of recipients in blocks from..to, inclusive.
	TransferLogs(ctx context.Context, from, to uint64, recipients []common.Address) ([]types.Log, error)
	// AuthorizationUsed reports whether the authorizer's EIP-3009 nonce is used after the given block.
	AuthorizationUsed(ctx context.Context, authorizer common.Address, nonce common.Hash, block uint64) (bool, error)
	// TokenDomain is the token's EIP-712 name and version.
	TokenDomain(ctx context.Context) (name, version string, err error)
}

// EVM implements Adapter over a JSON-RPC client.
type EVM struct {
	c     *ethclient.Client
	token common.Address
}

// NewEVM returns the adapter for the token at token.
func NewEVM(c *ethclient.Client, token common.Address) *EVM { return &EVM{c: c, token: token} }

var _ Adapter = (*EVM)(nil)

func height(block uint64) *big.Int { return new(big.Int).SetUint64(block) }

// PendingNonce implements Adapter.
func (e *EVM) PendingNonce(ctx context.Context, addr common.Address) (uint64, error) {
	n, err := e.c.PendingNonceAt(ctx, addr)
	return n, redact(err)
}

// NonceAt implements Adapter.
func (e *EVM) NonceAt(ctx context.Context, addr common.Address, block uint64) (uint64, error) {
	n, err := e.c.NonceAt(ctx, addr, height(block))
	return n, redact(err)
}

// SuggestFees implements Adapter.
func (e *EVM) SuggestFees(ctx context.Context) (maxFee, tip int64, err error) {
	head, err := e.c.HeaderByNumber(ctx, nil)
	if err != nil {
		return 0, 0, redact(err)
	}
	if head.BaseFee == nil {
		return 0, 0, errors.New("chain: the newest block has no base fee (not EIP-1559)")
	}
	tipWei, err := e.c.SuggestGasTipCap(ctx)
	if err != nil {
		return 0, 0, redact(err)
	}
	fee := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tipWei)
	if !fee.IsInt64() {
		return 0, 0, fmt.Errorf("chain: fee cap %s wei does not fit int64", fee)
	}
	return fee.Int64(), tipWei.Int64(), nil
}

// Send implements Adapter.
func (e *EVM) Send(ctx context.Context, raw []byte) error {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return fmt.Errorf("chain: decode raw transaction: %w", err)
	}
	if err := e.c.SendTransaction(ctx, tx); err != nil && !isSubmitted(err) {
		return redact(err)
	}
	return nil
}

// LocalChainID is Anvil's chain: the only one where an account the node holds unlocked may send (the mock ramp
// provider).
const LocalChainID = 31337

// UnlockedSigner signs with an account the node holds unlocked (Anvil's dev accounts): the local mock ramp provider only.
type UnlockedSigner interface {
	SignUnlocked(ctx context.Context, from common.Address, tx *types.DynamicFeeTx) ([]byte, error)
}

var _ UnlockedSigner = (*EVM)(nil)

// SignUnlocked asks the node to sign tx as from with eth_signTransaction and returns the signed transaction's typed
// encoding. It never sends: the bytes are stored before they are sent, like every other attempt.
func (e *EVM) SignUnlocked(ctx context.Context, from common.Address, tx *types.DynamicFeeTx) ([]byte, error) {
	req := map[string]any{
		"from": from, "type": hexutil.Uint64(types.DynamicFeeTxType), "chainId": (*hexutil.Big)(tx.ChainID),
		"nonce": hexutil.Uint64(tx.Nonce), "gas": hexutil.Uint64(tx.Gas), "maxFeePerGas": (*hexutil.Big)(tx.GasFeeCap),
		"maxPriorityFeePerGas": (*hexutil.Big)(tx.GasTipCap), "to": tx.To, "value": (*hexutil.Big)(new(big.Int)),
		"input": hexutil.Bytes(tx.Data),
	}
	var raw hexutil.Bytes
	if err := e.c.Client().CallContext(ctx, &raw, "eth_signTransaction", req); err != nil {
		return nil, redact(err)
	}
	return raw, nil
}

// isSubmitted reports a send error that means the node has these bytes already, or has mined this nonce: geth says
// "already known", Anvil "transaction already imported", and both "nonce too low". "replacement transaction
// underpriced" is not one: the node holds another transaction and refused this one.
func isSubmitted(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "already known") || strings.Contains(text, "already imported") ||
		strings.Contains(text, "nonce too low")
}

// redact drops the RPC URL from a transport error: a provider URL can carry its API key, and these errors reach logs
// and Temporal's history.
func redact(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return fmt.Errorf("chain rpc %s: %w", u.Op, u.Err)
	}
	return err
}

// Receipt implements Adapter.
func (e *EVM) Receipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	r, err := e.c.TransactionReceipt(ctx, hash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, redact(err)
	}
	h, err := e.c.HeaderByNumber(ctx, r.BlockNumber)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, redact(err)
	}
	if h.Hash() != r.BlockHash { // a reorg replaced the block; the node may still serve the stale receipt
		return nil, nil
	}
	return r, nil
}

// Head implements Adapter.
func (e *EVM) Head(ctx context.Context) (uint64, error) {
	n, err := e.c.BlockNumber(ctx)
	return n, redact(err)
}

// TokenBalance implements Adapter.
func (e *EVM) TokenBalance(ctx context.Context, owner common.Address, block uint64) (int64, error) {
	out, err := e.c.CallContract(ctx, ethereum.CallMsg{To: &e.token, Data: usdc.PackBalanceOf(owner)}, height(block))
	if err != nil {
		return 0, redact(err)
	}
	return usdc.UnpackBalance(out)
}

// BlockHeader implements Adapter.
func (e *EVM) BlockHeader(ctx context.Context, block uint64) (*types.Header, error) {
	h, err := e.c.HeaderByNumber(ctx, height(block))
	return h, redact(err)
}

// TransferLogs implements Adapter. recipients must not be empty: an empty topic matches every recipient.
func (e *EVM) TransferLogs(ctx context.Context, from, to uint64, recipients []common.Address) ([]types.Log, error) {
	if len(recipients) == 0 {
		return nil, errors.New("chain: TransferLogs needs at least one recipient")
	}
	topics := make([]common.Hash, len(recipients))
	for i, r := range recipients {
		topics[i] = common.BytesToHash(r.Bytes())
	}
	logs, err := e.c.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: height(from), ToBlock: height(to), Addresses: []common.Address{e.token},
		Topics: [][]common.Hash{{usdc.TransferTopic()}, nil, topics},
	})
	return logs, redact(err)
}

// AuthorizationUsed implements Adapter.
func (e *EVM) AuthorizationUsed(ctx context.Context, authorizer common.Address, nonce common.Hash, block uint64) (bool, error) {
	out, err := e.c.CallContract(ctx, ethereum.CallMsg{To: &e.token, Data: usdc.PackAuthorizationState(authorizer, nonce)}, height(block))
	if err != nil {
		return false, redact(err)
	}
	return usdc.UnpackAuthorizationState(out)
}

// TokenDomain implements Adapter.
func (e *EVM) TokenDomain(ctx context.Context) (name, version string, err error) {
	if name, err = e.callString(ctx, "name"); err != nil {
		return "", "", err
	}
	version, err = e.callString(ctx, "version")
	return name, version, err
}

func (e *EVM) callString(ctx context.Context, method string) (string, error) {
	data, err := usdc.ABI().Pack(method)
	if err != nil {
		return "", err
	}
	out, err := e.c.CallContract(ctx, ethereum.CallMsg{To: &e.token, Data: data}, nil)
	if err != nil {
		return "", redact(err)
	}
	vals, err := usdc.ABI().Unpack(method, out)
	if err != nil {
		return "", fmt.Errorf("chain: token %s(): %w", method, err)
	}
	return vals[0].(string), nil
}

// CheckTokenDomain fails unless the token's EIP-712 name and version are the configured ones: authorizations signed for
// another domain would all revert.
func CheckTokenDomain(ctx context.Context, a Adapter, name, version string) error {
	gotName, gotVersion, err := a.TokenDomain(ctx)
	if err != nil {
		return fmt.Errorf("chain: read the token's EIP-712 domain: %w", err)
	}
	if gotName != name || gotVersion != version {
		return fmt.Errorf("chain: the token's EIP-712 domain is %q version %q, configured %q version %q", gotName, gotVersion, name, version)
	}
	return nil
}
