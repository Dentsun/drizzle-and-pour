// Package usdc is how Drizzle's components talk to the USDC token: a hand-written ABI for the few calls and the one
// event they use (ADR 0070), pack and unpack helpers, the EIP-3009 digest, and the cent and base-unit conversions.
// Amounts are int64 base units (6 decimals); a helper refuses a negative one rather than wrap it into a uint256.
package usdc

import (
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// BaseUnitsPerCent is how many 6-decimal base units make one cent.
const BaseUnitsPerCent = 10_000

// BaseFromCents converts cents to base units. It does not guard against overflow: int64 cents reach 9.2e13 dollars.
func BaseFromCents(cents int64) int64 { return cents * BaseUnitsPerCent }

// SplitBase splits base units into whole cents and the sub-cent remainder (dust).
func SplitBase(base int64) (cents, dust int64) {
	return base / BaseUnitsPerCent, base % BaseUnitsPerCent
}

//go:embed abi.json
var abiJSON string

// ABI is the token's calls and event as the Drizzle components use them.
var ABI = sync.OnceValue(func() abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		panic(fmt.Sprintf("usdc: abi.json: %v", err))
	}
	return parsed
})

// TransferTopic is topic 0 of the token's Transfer event.
func TransferTopic() common.Hash { return ABI().Events["Transfer"].ID }

var errNegative = errors.New("usdc: negative amount")

func amount(base int64) (*big.Int, error) {
	if base < 0 {
		return nil, errNegative
	}
	return big.NewInt(base), nil
}

func fromAmount(v *big.Int) (int64, error) {
	if !v.IsInt64() {
		return 0, fmt.Errorf("usdc: amount %s does not fit int64", v)
	}
	return v.Int64(), nil
}

// PackBalanceOf is the call data of balanceOf(owner).
func PackBalanceOf(owner common.Address) []byte {
	data, err := ABI().Pack("balanceOf", owner)
	if err != nil {
		panic(err) // the argument types are fixed, so this is a bug in abi.json
	}
	return data
}

// UnpackBalance reads the output of balanceOf.
func UnpackBalance(out []byte) (int64, error) {
	vals, err := ABI().Unpack("balanceOf", out)
	if err != nil {
		return 0, err
	}
	return fromAmount(vals[0].(*big.Int))
}

// PackTransfer is the call data of transfer(to, base).
func PackTransfer(to common.Address, base int64) ([]byte, error) {
	v, err := amount(base)
	if err != nil {
		return nil, err
	}
	return ABI().Pack("transfer", to, v)
}

// PackMint is the call data of mint(to, base).
func PackMint(to common.Address, base int64) ([]byte, error) {
	v, err := amount(base)
	if err != nil {
		return nil, err
	}
	return ABI().Pack("mint", to, v)
}

// PackAuthorizationState is the call data of authorizationState(authorizer, nonce).
func PackAuthorizationState(authorizer common.Address, nonce common.Hash) []byte {
	data, err := ABI().Pack("authorizationState", authorizer, nonce)
	if err != nil {
		panic(err)
	}
	return data
}

// UnpackAuthorizationState reads the output of authorizationState: whether the nonce is used.
func UnpackAuthorizationState(out []byte) (bool, error) {
	vals, err := ABI().Unpack("authorizationState", out)
	if err != nil {
		return false, err
	}
	return vals[0].(bool), nil
}

// unpackCall checks the selector of call data and returns its arguments.
func unpackCall(method string, data []byte) ([]any, error) {
	m := ABI().Methods[method]
	if len(data) < 4 || string(data[:4]) != string(m.ID) {
		return nil, fmt.Errorf("usdc: call data is not %s", method)
	}
	return m.Inputs.Unpack(data[4:])
}

// UnpackTransfer decodes transfer call data; the signer's allow-list reads a call through it.
func UnpackTransfer(data []byte) (to common.Address, base int64, err error) {
	args, err := unpackCall("transfer", data)
	if err != nil {
		return common.Address{}, 0, err
	}
	base, err = fromAmount(args[1].(*big.Int))
	return args[0].(common.Address), base, err
}

// UnpackTransferLog decodes a Transfer event log.
func UnpackTransferLog(log types.Log) (from, to common.Address, base int64, err error) {
	if len(log.Topics) != 3 || log.Topics[0] != TransferTopic() {
		return from, to, 0, errors.New("usdc: not a Transfer log")
	}
	vals, err := ABI().Events["Transfer"].Inputs.NonIndexed().Unpack(log.Data)
	if err != nil {
		return from, to, 0, err
	}
	base, err = fromAmount(vals[0].(*big.Int))
	return common.BytesToAddress(log.Topics[1].Bytes()), common.BytesToAddress(log.Topics[2].Bytes()), base, err
}
