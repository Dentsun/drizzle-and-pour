package hsm_test

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/hsm"
)

// testKeySeed derives the throwaway signing key, so no key literal sits in the repo.
const testKeySeed = "drizzle-and-pour signature test key"

// Each vector is a deterministic signature of hash by the key derived from
// testKeySeed: the raw low-s form, the high-s form (s replaced by n - s) and the
// recovery id of the low-s form.
var vectors = []struct {
	name, hash, lowS, highS string
	v                       byte
}{
	{
		name:  "recovery id 1",
		hash:  "a61eec500e9dc9ad9f23dc2edda79058708554ee1a8844ac100867a3ddddb2fa",
		lowS:  "6d712154f14bc8e541c281cc68d3cc3cab0d68aab692ba565791f68cb40ee0555aee6eedb4ae66490b4423638e16e54506246e2a781549f5bf62d3de0d425902",
		highS: "6d712154f14bc8e541c281cc68d3cc3cab0d68aab692ba565791f68cb40ee055a51191124b5199b6f4bbdc9c71e91ab9b48a6ebc37335646006f8aaec2f3e83f",
		v:     1,
	},
	{
		name:  "recovery id 0",
		hash:  "de85787eff556cabdf06bda79a0ef121fea8cdb94924779a25f3dd4320a7970c",
		lowS:  "1034b1e4f7c89ac962954452108d2cf7a7c615f4ca3bf8c1a5f7dcbdf786e79c19a377f3fa4979b35288aed530b4eacc539dbfeeca847c47cc4ef056b7888cf0",
		highS: "1034b1e4f7c89ac962954452108d2cf7a7c615f4ca3bf8c1a5f7dcbdf786e79ce65c880c05b6864cad77512acf4b153267111cf7e4c423f3f3836e3618adb451",
		v:     0,
	},
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte(testKeySeed)))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestToEthereumSignature(t *testing.T) {
	key := testKey(t)
	wantAddr := crypto.PubkeyToAddress(key.PublicKey)
	halfN := new(big.Int).Rsh(crypto.S256().Params().N, 1)

	for _, v := range vectors {
		hash := common.BytesToHash(mustHex(t, v.hash))
		for form, raw := range map[string]string{"low s": v.lowS, "high s": v.highS} {
			t.Run(v.name+" "+form, func(t *testing.T) {
				sig, err := hsm.ToEthereumSignature(mustHex(t, raw), hash, &key.PublicKey)
				if err != nil {
					t.Fatal(err)
				}
				want := append(mustHex(t, v.lowS), v.v)
				if !bytes.Equal(sig, want) {
					t.Fatalf("signature = %x, want %x", sig, want)
				}
				if s := new(big.Int).SetBytes(sig[32:64]); s.Cmp(halfN) > 0 {
					t.Fatalf("s is still high: %x", sig[32:64])
				}
				pub, err := crypto.Ecrecover(hash[:], sig)
				if err != nil {
					t.Fatal(err)
				}
				recovered, err := crypto.UnmarshalPubkey(pub)
				if err != nil {
					t.Fatal(err)
				}
				if got := crypto.PubkeyToAddress(*recovered); got != wantAddr {
					t.Fatalf("recovered %s, want %s", got, wantAddr)
				}
			})
		}
	}
}

func TestToEthereumSignatureRejects(t *testing.T) {
	key := testKey(t)
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	v := vectors[0]
	hash := common.BytesToHash(mustHex(t, v.hash))
	raw := mustHex(t, v.lowS)

	tests := []struct {
		name string
		raw  []byte
		hash common.Hash
		pub  *ecdsa.PublicKey
	}{
		{"signed by another key", raw, hash, &other.PublicKey},
		{"different hash", raw, common.Hash{1}, &key.PublicKey},
		{"empty", nil, hash, &key.PublicKey},
		{"too short", raw[:63], hash, &key.PublicKey},
		{"too long", append(append([]byte{}, raw...), 0), hash, &key.PublicKey},
		{"all zero", make([]byte, 64), hash, &key.PublicKey},
		{"nil key", raw, hash, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if sig, err := hsm.ToEthereumSignature(tt.raw, tt.hash, tt.pub); err == nil {
				t.Fatalf("got signature %x, want error", sig)
			}
		})
	}
}
