// Package hsm signs Ethereum hashes with keys held in a PKCS#11 token.
package hsm

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// ToEthereumSignature turns the raw r||s signature a PKCS#11 token returns into
// the 65-byte r||s||v form Ethereum accepts. Tokens do not normalise s, and Ethereum
// rejects a high s, so s becomes n - s when it is above n/2. The recovery id v is
// the one (0 or 1) whose recovered key is pub; there is no go-ethereum helper that
// derives it for a signature made elsewhere.
func ToEthereumSignature(raw []byte, hash common.Hash, pub *ecdsa.PublicKey) ([]byte, error) {
	if len(raw) != 64 {
		return nil, fmt.Errorf("raw signature is %d bytes, want 64", len(raw))
	}
	if pub == nil || pub.X == nil || pub.Y == nil {
		return nil, errors.New("public key is missing")
	}

	n := crypto.S256().Params().N
	r := new(big.Int).SetBytes(raw[:32])
	s := new(big.Int).SetBytes(raw[32:])
	if r.Sign() == 0 || r.Cmp(n) >= 0 || s.Sign() == 0 || s.Cmp(n) >= 0 {
		return nil, errors.New("signature r or s is outside [1, n-1]")
	}
	if s.Cmp(new(big.Int).Rsh(n, 1)) > 0 {
		s.Sub(n, s)
	}

	sig := make([]byte, 65)
	copy(sig, raw[:32])
	s.FillBytes(sig[32:64])
	for v := byte(0); v < 2; v++ {
		sig[64] = v
		if got, err := crypto.SigToPub(hash[:], sig); err == nil && got.X.Cmp(pub.X) == 0 && got.Y.Cmp(pub.Y) == 0 {
			return sig, nil
		}
	}
	return nil, errors.New("signature does not recover to the given public key")
}
