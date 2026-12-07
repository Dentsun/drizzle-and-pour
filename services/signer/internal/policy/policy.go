// Package policy decides what the signer may sign. It decodes every request and allows only three transactions from
// the treasury key and one kind of authorization from a deposit key; anything it cannot decode is refused. It is pure:
// the caller looks the key up and does the signing.
package policy

import (
	"bytes"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

const (
	allowed             = signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED
	tokenNotAllowed     = signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED
	recipientNotAllowed = signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED
	overCap             = signerv1.SignerReason_SIGNER_REASON_OVER_CAP
	unknownKey          = signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY
	malformed           = signerv1.SignerReason_SIGNER_REASON_MALFORMED
)

// Config is what the signer allows.
type Config struct {
	// Domain is the token's EIP-712 domain: its chain is the only chain signed for, its token the only contract called.
	Domain usdc.Domain
	// Recipients are the addresses a USDC transfer may pay.
	Recipients map[common.Address]bool
	// CapBase is the largest USDC transfer, in base units.
	CapBase int64
}

// Key is the signing key as the signer's keys table holds it.
type Key struct {
	Address common.Address
	Purpose signerv1.KeyPurpose
}

// Transaction returns the unsigned EIP-1559 transaction the request describes when it is one of the three allowed
// shapes, sent from key (nil when no key has the label):
//  1. a USDC transfer to an allowed recipient, at most the cap;
//  2. a USDC transferWithAuthorization that pays the treasury (a sweep);
//  3. a zero-value transfer from the treasury to itself with no data (a nonce cancel).
//
// Otherwise it returns the refusal reason.
func (c Config) Transaction(key *Key, req *signerv1.SignTransactionRequest) (*types.Transaction, signerv1.SignerReason) {
	if key == nil || key.Purpose != signerv1.KeyPurpose_KEY_PURPOSE_TREASURY {
		return nil, unknownKey
	}
	if new(big.Int).SetUint64(req.GetChainId()).Cmp(big.NewInt(c.Domain.ChainID)) != 0 || !isAddress(req.GetTo()) ||
		req.GetValueWei() < 0 || req.GetMaxFeePerGas() < 0 || req.GetMaxPriorityFeePerGas() < 0 {
		return nil, malformed
	}
	to := common.HexToAddress(req.GetTo())
	switch to {
	case key.Address:
		if req.GetValueWei() != 0 || len(req.GetData()) != 0 {
			return nil, tokenNotAllowed
		}
	case c.Domain.Token:
		if req.GetValueWei() != 0 {
			return nil, tokenNotAllowed
		}
		if reason := c.tokenCall(key.Address, req.GetData()); reason != allowed {
			return nil, reason
		}
	default:
		return nil, tokenNotAllowed
	}
	return types.NewTx(&types.DynamicFeeTx{
		ChainID:   big.NewInt(c.Domain.ChainID),
		Nonce:     req.GetNonce(),
		GasTipCap: big.NewInt(req.GetMaxPriorityFeePerGas()),
		GasFeeCap: big.NewInt(req.GetMaxFeePerGas()),
		Gas:       req.GetGasLimit(),
		To:        &to,
		Value:     new(big.Int),
		Data:      req.GetData(),
	}), allowed
}

// tokenCall checks call data sent to the token. Decoded arguments are packed again and compared, because the ABI
// decoder ignores trailing bytes and dirty padding, and the signer signs only what it has fully read.
func (c Config) tokenCall(treasury common.Address, data []byte) signerv1.SignerReason {
	if len(data) < 4 {
		return tokenNotAllowed
	}
	methods := usdc.ABI().Methods
	switch selector := data[:4]; {
	case bytes.Equal(selector, methods["transfer"].ID):
		to, base, err := usdc.UnpackTransfer(data)
		if err != nil {
			return malformed
		}
		if packed, err := usdc.PackTransfer(to, base); err != nil || !bytes.Equal(packed, data) {
			return malformed
		}
		if !c.Recipients[to] {
			return recipientNotAllowed
		}
		if base > c.CapBase {
			return overCap
		}
	case bytes.Equal(selector, methods["transferWithAuthorization"].ID):
		auth, sig, err := usdc.UnpackTransferWithAuthorization(data)
		if err != nil {
			return malformed
		}
		if packed, err := usdc.PackTransferWithAuthorization(auth, sig); err != nil || !bytes.Equal(packed, data) {
			return malformed
		}
		if auth.To != treasury {
			return recipientNotAllowed
		}
	default:
		return tokenNotAllowed
	}
	return allowed
}

// Authorization returns the EIP-712 digest a deposit key signs for an EIP-3009 transferWithAuthorization, when the
// authorization moves the key's own funds to the treasury (nil when no treasury key exists yet). Otherwise it returns
// the refusal reason.
func (c Config) Authorization(key *Key, treasury *common.Address, req *signerv1.SignTransferAuthorizationRequest) (common.Hash, signerv1.SignerReason) {
	if key == nil || key.Purpose != signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT {
		return common.Hash{}, unknownKey
	}
	if !isAddress(req.GetFrom()) || !isAddress(req.GetTo()) || len(req.GetNonce()) != common.HashLength ||
		req.GetValidAfter() > math.MaxInt64 || req.GetValidBefore() > math.MaxInt64 ||
		common.HexToAddress(req.GetFrom()) != key.Address {
		return common.Hash{}, malformed
	}
	to := common.HexToAddress(req.GetTo())
	if treasury == nil || to != *treasury {
		return common.Hash{}, recipientNotAllowed
	}
	digest, err := usdc.TransferAuthorizationDigest(c.Domain, usdc.Authorization{
		From: key.Address, To: to, Value: req.GetValueBase(),
		ValidAfter: int64(req.GetValidAfter()), ValidBefore: int64(req.GetValidBefore()), //nolint:gosec // G115: bounded above
		Nonce: common.BytesToHash(req.GetNonce()),
	})
	if err != nil {
		return common.Hash{}, malformed
	}
	return digest, allowed
}

// isAddress accepts only 0x and 40 hex digits; common.HexToAddress alone would quietly pad or cut anything else.
func isAddress(s string) bool { return len(s) == 42 && common.IsHexAddress(s) }
