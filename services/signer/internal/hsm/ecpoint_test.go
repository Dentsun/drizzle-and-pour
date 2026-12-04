package hsm

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestParseECPoint(t *testing.T) {
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("drizzle-and-pour ec point test key")))
	if err != nil {
		t.Fatal(err)
	}
	point := crypto.FromECDSAPub(&key.PublicKey)
	valid := append([]byte{0x04, 0x41}, point...)
	offCurve := append([]byte{}, valid...)
	offCurve[len(offCurve)-1] ^= 1

	t.Run("valid", func(t *testing.T) {
		pub, err := parseECPoint(valid)
		if err != nil {
			t.Fatal(err)
		}
		if got := crypto.FromECDSAPub(pub); !bytes.Equal(got, point) {
			t.Fatalf("point = %x, want %x", got, point)
		}
	})

	rejects := map[string][]byte{
		"empty":          nil,
		"too short":      valid[:66],
		"too long":       append(append([]byte{}, valid...), 0),
		"wrong DER tag":  append([]byte{0x03, 0x41}, point...),
		"wrong DER len":  append([]byte{0x04, 0x40}, point...),
		"not on curve":   offCurve,
		"compressed tag": append([]byte{0x04, 0x41, 0x02}, point[1:]...),
	}
	for name, der := range rejects {
		t.Run(name, func(t *testing.T) {
			if pub, err := parseECPoint(der); err == nil {
				t.Fatalf("got key %x, want error", crypto.FromECDSAPub(pub))
			}
		})
	}
}
