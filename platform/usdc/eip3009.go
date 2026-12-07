package usdc

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	domainTypeHash                = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	transferAuthorizationTypeHash = crypto.Keccak256Hash([]byte("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"))
)

// Domain is the token's EIP-712 domain.
type Domain struct {
	Name, Version string
	ChainID       int64
	Token         common.Address
}

// NewDomain is the domain of a token named "USDC", version "2", like Circle's and MockUSDC.
func NewDomain(chainID int64, token common.Address) Domain {
	return Domain{Name: "USDC", Version: "2", ChainID: chainID, Token: token}
}

// Authorization is an EIP-3009 transferWithAuthorization: From signs, and anyone may submit it.
type Authorization struct {
	From, To                common.Address
	Value                   int64
	ValidAfter, ValidBefore int64
	Nonce                   common.Hash
}

// Signature is the (v, r, s) of an authorization; V is 27 or 28.
type Signature struct {
	V    uint8
	R, S common.Hash
}

// SignatureFromBytes splits a 65-byte r‖s‖v signature, as the signer returns it. It refuses any other length and a v
// other than 27 or 28, the only values the token's ecrecover accepts.
func SignatureFromBytes(b []byte) (Signature, error) {
	if len(b) != 65 {
		return Signature{}, fmt.Errorf("usdc: signature is %d bytes, want 65", len(b))
	}
	if b[64] != 27 && b[64] != 28 {
		return Signature{}, fmt.Errorf("usdc: signature v is %d, want 27 or 28", b[64])
	}
	return Signature{V: b[64], R: common.BytesToHash(b[:32]), S: common.BytesToHash(b[32:64])}, nil
}

func word(v int64) []byte { return common.LeftPadBytes(big.NewInt(v).Bytes(), 32) }

// Separator is the domain separator the token computes in DOMAIN_SEPARATOR().
func (d Domain) Separator() common.Hash {
	return crypto.Keccak256Hash(domainTypeHash[:], crypto.Keccak256([]byte(d.Name)), crypto.Keccak256([]byte(d.Version)),
		word(d.ChainID), common.LeftPadBytes(d.Token[:], 32))
}

// TransferAuthorizationDigest is the hash From signs for a.
// It rejects negatives, which `word` would otherwise encode as their absolute value.
func TransferAuthorizationDigest(d Domain, a Authorization) (common.Hash, error) {
	if a.Value < 0 || a.ValidAfter < 0 || a.ValidBefore < 0 {
		return common.Hash{}, errNegative
	}
	structHash := crypto.Keccak256(transferAuthorizationTypeHash[:], common.LeftPadBytes(a.From[:], 32), common.LeftPadBytes(a.To[:], 32),
		word(a.Value), word(a.ValidAfter), word(a.ValidBefore), a.Nonce[:])
	separator := d.Separator()
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, separator[:], structHash), nil
}

// PackTransferWithAuthorization is the call data of transferWithAuthorization.
func PackTransferWithAuthorization(a Authorization, sig Signature) ([]byte, error) {
	if a.Value < 0 || a.ValidAfter < 0 || a.ValidBefore < 0 {
		return nil, errNegative
	}
	return ABI().Pack("transferWithAuthorization", a.From, a.To, big.NewInt(a.Value), big.NewInt(a.ValidAfter), big.NewInt(a.ValidBefore),
		a.Nonce, sig.V, sig.R, sig.S)
}

// UnpackTransferWithAuthorization decodes transferWithAuthorization call data.
func UnpackTransferWithAuthorization(data []byte) (Authorization, Signature, error) {
	args, err := unpackCall("transferWithAuthorization", data)
	if err != nil {
		return Authorization{}, Signature{}, err
	}
	var a Authorization
	a.From, a.To = args[0].(common.Address), args[1].(common.Address)
	for i, dst := range []*int64{&a.Value, &a.ValidAfter, &a.ValidBefore} {
		if *dst, err = fromAmount(args[2+i].(*big.Int)); err != nil {
			return Authorization{}, Signature{}, err
		}
	}
	a.Nonce = args[5].([32]byte)
	return a, Signature{V: args[6].(uint8), R: args[7].([32]byte), S: args[8].([32]byte)}, nil
}
