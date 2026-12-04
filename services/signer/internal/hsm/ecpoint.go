package hsm

import (
	"crypto/ecdsa"
	"fmt"

	"github.com/ethereum/go-ethereum/crypto"
)

// parseECPoint reads a CKA_EC_POINT value: a DER OCTET STRING (04 41) around the
// 65-byte uncompressed point. It rejects points that are not on secp256k1.
func parseECPoint(der []byte) (*ecdsa.PublicKey, error) {
	if len(der) != 67 || der[0] != 0x04 || der[1] != 0x41 {
		return nil, fmt.Errorf("unexpected EC point encoding (%d bytes)", len(der))
	}
	return crypto.UnmarshalPubkey(der[2:])
}
