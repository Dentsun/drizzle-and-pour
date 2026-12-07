// Package keys is the signer's view of its key store and the signing steps built on it. The HSM (hsm.Module, behind
// the softhsm build tag) implements Keys in the binary; signertest has an in-memory one for tests.
package keys

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Keys makes secp256k1 keys under a label and signs hashes with them. A private key never leaves it.
type Keys interface {
	// GenerateKey makes a key under label and returns its address. It fails when the label is taken.
	GenerateKey(label string) (common.Address, error)
	// SignHash returns the 65-byte r||s||v signature (v is 0 or 1, s in the low half) of hash by the key under label.
	SignHash(label string, hash common.Hash) ([]byte, error)
}

// SignTransaction signs tx with the key under label for tx's chain.
func SignTransaction(k Keys, label string, tx *types.Transaction) (*types.Transaction, error) {
	signer := types.LatestSignerForChainID(tx.ChainId())
	sig, err := k.SignHash(label, signer.Hash(tx))
	if err != nil {
		return nil, err
	}
	return tx.WithSignature(signer, sig)
}

// SignDigest signs an EIP-712 digest and returns r||s||v with v as 27 or 28, the form the token's ecrecover takes.
func SignDigest(k Keys, label string, digest common.Hash) ([]byte, error) {
	sig, err := k.SignHash(label, digest)
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

// addressProbe is signed only to recover a key's public half; it is no transaction's or authorization's hash.
var addressProbe = crypto.Keccak256Hash([]byte("drizzle signer: address probe"))

// Address returns the address of the key under label, read back from a signature, for a key the store holds but the
// signer's database has lost (made just before a crash).
func Address(k Keys, label string) (common.Address, error) {
	sig, err := k.SignHash(label, addressProbe)
	if err != nil {
		return common.Address{}, err
	}
	pub, err := crypto.SigToPub(addressProbe[:], sig)
	if err != nil {
		return common.Address{}, fmt.Errorf("recover the address of %q: %w", label, err)
	}
	return crypto.PubkeyToAddress(*pub), nil
}
